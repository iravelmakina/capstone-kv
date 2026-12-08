// Package store keeps a replica's keys in memory and makes every change durable in an
// append-only log on disk, replayed at start (ADR-0013). From M3 the same log is the
// replication log (ADR-0022): followers receive the leader's records byte for byte.
//
// Record format (integers big-endian); puts and deletes are written in format 2 (ADR-0028),
// format 1 records (M3) are still read, with stamp 0:
//
//	[1 B format version][4 B body length n]
//	body, format 1: [8 B epoch][8 B LSN][8 B prev hash][1 B op: 1=put, 2=delete][2 B key length][key][value]
//	body, format 2: [8 B epoch][8 B LSN][8 B prev hash][8 B HLC stamp][1 B op][2 B key length][key][value]
//	body, format 3: as format 2, with three more ops (ADR-0033)
//	[4 B CRC-32C over everything before it]
//
// Format 3 adds migration control records, written in format 3 only; puts and deletes stay
// in format 2, so a log without migrations is still readable by an M4 binary:
//
//   - freeze (3): the key field is an ID, the value a description of a set of keys that
//     this replica set refuses writes to from this record on (the keys moving away in a
//     ring change; the store doesn't interpret it, a FrozenCheck does);
//   - unfreeze (4): lifts the freeze with that ID;
//   - purge (5): the value lists keys (at most MaxPurgeKeys) to drop from the map without a
//     tombstone, after they moved to another replica set.
//
// A complete record in a format this binary doesn't know is refused at Open, wherever it is
// in the file, rather than cut off as if a crash had torn it.
//
// The stamp is a hybrid logical clock: physical milliseconds in the high 48 bits, a
// counter in the low 16. A leader's own stamps rise with every record; a key's stamps
// rise with every write to it (last-write-wins, ADR-0028).
//
// LSNs start at 1 and grow by 1. "prev hash" is xxhash64 of the previous record's bytes
// (0 for the first), so two logs that differ anywhere differ in every later link. A key's
// version is (epoch, LSN) of its last write; a delete leaves a tombstone with its version.
//
// A damaged record is handled by where it is (ADR-0018):
//
//   - at the end of the file (cut short, or its declared end reaches the end of the
//     file): a crash during an append. Replay keeps everything before it and cuts it off;
//   - followed by more bytes: damage in the middle, which a crash can't cause. Open fails
//     and names the offset; a person decides (or rebuilds the replica from the leader).
//
// A failed write is cut back the same way before the error is returned.
package store

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cespare/xxhash/v2"
)

const (
	OpPut      byte = 1
	OpDelete   byte = 2
	OpFreeze   byte = 3 // format 3 only (ADR-0033)
	OpUnfreeze byte = 4
	OpPurge    byte = 5

	// MaxPurgeKeys is the most keys one purge record lists (ADR-0033: batches of 1,000).
	MaxPurgeKeys = 1000

	format1       byte = 1                 // M3: no stamp
	formatVersion byte = 2                 // M4: with the HLC stamp; every new put and delete
	format3       byte = 3                 // M5: format 2 plus the migration control ops
	prefixSize         = 1 + 4             // format version + body length
	bodyFixed1         = 8 + 8 + 8 + 1 + 2 // epoch, LSN, prev hash, op, key length
	bodyFixed          = bodyFixed1 + 8    // format 2 adds the stamp
	sumSize            = 4                 // CRC-32C
	Overhead           = prefixSize + bodyFixed + sumSize
	maxRecord          = 8 << 20 // 8 MiB: anything longer is treated as a damaged length field
	maxKey             = 1<<16 - 1
)

// castagnoli is CRC-32C, the checksum variant with hardware support on x86 and ARM.
var castagnoli = crc32.MakeTable(crc32.Castagnoli)

var (
	// ErrDamaged: the log is damaged somewhere other than its last record (ADR-0018).
	ErrDamaged = errors.New("log damaged in the middle")
	// ErrGap: a replicated record doesn't follow the last one (a missing LSN).
	ErrGap = errors.New("record doesn't follow the last one")
	// ErrBrokenChain: a record's prev hash doesn't match this log's last record, so this
	// log and the sender's disagree about an earlier record (ADR-0022).
	ErrBrokenChain = errors.New("hash chain broken")
	// ErrStaleEpoch: a write carries an epoch older than the log's last record.
	ErrStaleEpoch = errors.New("epoch older than the log's")
	// ErrSuperseded: the key's latest record has a stamp at least as high as the write's,
	// so the write loses (last-write-wins, ADR-0028) and isn't appended.
	ErrSuperseded = errors.New("superseded by a newer write")
	// ErrPrecondition: an If-Match or If-None-Match condition doesn't hold.
	ErrPrecondition = errors.New("precondition failed")
	// ErrFrozen: the key is in a frozen set (a migration's cutover, ADR-0033); its writes
	// go to the replica set it moves to.
	ErrFrozen = errors.New("key is frozen: it is moving to another shard")
	// ErrNewerFormat: the log has a complete record in a format this binary doesn't know,
	// written by a newer release. Open refuses it instead of losing it.
	ErrNewerFormat = errors.New("log written by a newer release")
)

// FrozenCheck reports whether key belongs to a frozen set, given the set's description
// (a freeze record's value). The replica supplies it; the store keeps it opaque.
type FrozenCheck func(desc []byte, key string) bool

// Version orders writes: epoch first, then LSN.
type Version struct {
	Epoch uint64 `json:"epoch"`
	LSN   uint64 `json:"lsn"`
}

// Less reports whether v is older than o.
func (v Version) Less(o Version) bool {
	if v.Epoch != o.Epoch {
		return v.Epoch < o.Epoch
	}
	return v.LSN < o.LSN
}

// Record is one decoded log record.
type Record struct {
	Epoch, LSN, Prev uint64
	Stamp            uint64 // HLC stamp; 0 for format 1 records
	Op               byte
	Key              string
	Value            []byte
	format           byte // as read; 0 means "write in the current format"
}

// Version returns the record's version.
func (r Record) Version() Version { return Version{r.Epoch, r.LSN} }

// Entry is what the store holds for a key: its last value or a tombstone, and its version
// and stamp.
type Entry struct {
	Value   []byte
	Version Version
	Stamp   uint64
	Deleted bool
}

// Head is a key's latest record in the log, committed or not: what last-write-wins and
// conditional writes compare against (ADR-0028).
type Head struct {
	Stamp   uint64
	LSN     uint64
	Deleted bool
}

// meta is what the store remembers about each record without reading the file; the
// record with LSN n is meta[n-1].
type meta struct {
	offset int64
	epoch  uint64
	hash   uint64
}

// logFile is what the store needs from the log file for writing; *os.File has it. Tests
// swap in a file that fails on purpose.
type logFile interface {
	io.Writer
	io.Seeker
	io.Closer
	Sync() error
	Truncate(size int64) error
}

// Store is a durable key-value map over a log. Safe for concurrent use.
type Store struct {
	mu    sync.RWMutex
	data  map[string]Entry
	heads map[string]Head // each key's latest record in the log
	clock uint64          // the highest stamp in the log: the HLC's last value
	// frozen holds the active freezes, ID -> description. Like heads it is log state: a
	// freeze counts from its append, committed or not, because writes are decided against
	// it (ADR-0033: the leader refuses from the moment it appends the record).
	frozen      map[string][]byte
	frozenCheck FrozenCheck // nil: freezes are recorded but refuse nothing
	recs        []meta
	path        string
	f           logFile  // appends
	rf          *os.File // reads (ReadAfter, rebuild after truncation); ReadAt is safe concurrently
	end         int64    // offset just after the last good record: where the next append goes
	// broken is set when a failed write couldn't be cut back: from then on every write
	// fails, so nothing is ever appended after garbage. Cleared only by a restart.
	broken error
}

// Open loads (or creates) the log in dir and replays it into memory.
func Open(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "data.log")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, err
	}
	rf, err := os.Open(path)
	if err != nil {
		f.Close()
		return nil, err
	}
	s := &Store{path: path, f: f, rf: rf}
	info, err := f.Stat()
	if err != nil {
		s.closeFiles()
		return nil, err
	}
	good, err := s.replay(io.NewSectionReader(rf, 0, info.Size()), info.Size())
	if err != nil {
		s.closeFiles() // nothing is cut: the file stays as it was for a person to look at
		return nil, err
	}
	s.end = good
	// Drop a torn tail (if any) and position the file for appends.
	if err := s.cutBack(); err != nil {
		s.closeFiles()
		return nil, err
	}
	return s, nil
}

func (s *Store) closeFiles() {
	s.f.Close()
	s.rf.Close()
}

// replay rebuilds the map and the record index from the first size bytes of r and returns
// the offset just after the last good record. A damaged record that isn't the last thing
// in the file is an error (ErrDamaged).
func (s *Store) replay(r io.Reader, size int64) (int64, error) {
	s.data = map[string]Entry{}
	s.heads = map[string]Head{}
	s.frozen = map[string][]byte{}
	s.clock = 0
	s.recs = s.recs[:0]
	br := bufio.NewReader(r)
	var offset int64
	prefix := make([]byte, prefixSize)

	// damaged decides what a bad record at offset means, from where it says it ends.
	damaged := func(end int64, what string) (int64, error) {
		if end >= size {
			return offset, nil // the last record: torn by a crash, cut off by Open
		}
		return offset, fmt.Errorf("%w: %s: %s at offset %d, %d more bytes follow; "+
			"restore the file, or rebuild the replica from the leader",
			ErrDamaged, s.path, what, offset, size-end)
	}

	for {
		if _, err := io.ReadFull(br, prefix); err != nil {
			return offset, nil // clean end of file, or a prefix cut short: a torn tail
		}
		n := int64(binary.BigEndian.Uint32(prefix[1:5]))
		end := offset + prefixSize + n + sumSize
		if !knownFormat(prefix[0]) {
			if prefix[0] > format3 && n <= maxRecord && end <= size && complete(r, offset, end) {
				// A whole record from a newer release, not a torn tail: cutting it off
				// would silently drop what a newer binary wrote.
				return offset, fmt.Errorf("%w: %s: record format %d at offset %d; run a release that reads it",
					ErrNewerFormat, s.path, prefix[0], offset)
			}
			return damaged(end, fmt.Sprintf("unknown format version %d", prefix[0]))
		}
		if n < int64(bodyFixedOf(prefix[0])) || n > maxRecord {
			return damaged(end, "impossible record length")
		}
		b := make([]byte, prefixSize+n+sumSize)
		copy(b, prefix)
		if _, err := io.ReadFull(br, b[prefixSize:]); err != nil {
			return offset, nil // runs past the end of the file: a torn tail
		}
		rec, err := decode(b)
		if err != nil {
			return damaged(end, err.Error())
		}
		if err := s.follows(rec); err != nil {
			return damaged(end, err.Error())
		}
		s.recs = append(s.recs, meta{offset: offset, epoch: rec.Epoch, hash: xxhash.Sum64(b)})
		s.noteHead(rec)
		s.apply(rec)
		offset = end
	}
}

func knownFormat(f byte) bool { return f == format1 || f == formatVersion || f == format3 }

// complete reports whether a record of a format we can't parse has its checksum right, i.e.
// is whole. Only for the unknown-format check: it reads the record a second time, which
// is fine for something that happens at most once, at Open. r must be the reader replay
// got, a *io.SectionReader over the whole file.
func complete(r io.Reader, offset, end int64) bool {
	sr, ok := r.(*io.SectionReader)
	if !ok {
		return false
	}
	b := make([]byte, end-offset)
	if _, err := sr.ReadAt(b, offset); err != nil {
		return false
	}
	n := len(b) - sumSize
	return crc32.Checksum(b[:n], castagnoli) == binary.BigEndian.Uint32(b[n:])
}

// follows checks that rec can come right after the log's last record. Callers hold the lock.
func (s *Store) follows(rec Record) error {
	last, hash := s.lastLocked()
	switch {
	case rec.LSN != last.LSN+1:
		return fmt.Errorf("%w: LSN %d after %d", ErrGap, rec.LSN, last.LSN)
	case rec.Prev != hash:
		return fmt.Errorf("%w at LSN %d", ErrBrokenChain, rec.LSN)
	case rec.Epoch < last.Epoch:
		return fmt.Errorf("%w: epoch %d after %d", ErrBrokenChain, rec.Epoch, last.Epoch)
	}
	return nil
}

// bodyFixedOf is the fixed part of a body in the given format.
func bodyFixedOf(format byte) int {
	if format == format1 {
		return bodyFixed1
	}
	return bodyFixed
}

// encode builds the bytes of one complete record, in the format it was read in (a
// follower must store the leader's bytes exactly, or the hash chain breaks), or in the
// current format for a new record.
func (r Record) encode() []byte {
	format := r.format
	if format == 0 {
		format = formatVersion
	}
	fixed := bodyFixedOf(format)
	n := fixed + len(r.Key) + len(r.Value)
	b := make([]byte, prefixSize+n+sumSize)
	b[0] = format
	binary.BigEndian.PutUint32(b[1:5], uint32(n))
	p := b[prefixSize:]
	binary.BigEndian.PutUint64(p[0:8], r.Epoch)
	binary.BigEndian.PutUint64(p[8:16], r.LSN)
	binary.BigEndian.PutUint64(p[16:24], r.Prev)
	at := 24
	if format != format1 {
		binary.BigEndian.PutUint64(p[24:32], r.Stamp)
		at = 32
	}
	p[at] = r.Op
	binary.BigEndian.PutUint16(p[at+1:at+3], uint16(len(r.Key)))
	copy(p[fixed:], r.Key)
	copy(p[fixed+len(r.Key):], r.Value)
	binary.BigEndian.PutUint32(b[prefixSize+n:], crc32.Checksum(b[:prefixSize+n], castagnoli))
	return b
}

// decode parses the bytes of one complete record and checks its checksum.
func decode(b []byte) (Record, error) {
	if len(b) < prefixSize+bodyFixed1+sumSize || !knownFormat(b[0]) {
		return Record{}, errors.New("not a record")
	}
	fixed := bodyFixedOf(b[0])
	n := int(binary.BigEndian.Uint32(b[1:5]))
	if prefixSize+n+sumSize != len(b) {
		return Record{}, errors.New("length field doesn't match the record")
	}
	if crc32.Checksum(b[:prefixSize+n], castagnoli) != binary.BigEndian.Uint32(b[prefixSize+n:]) {
		return Record{}, errors.New("checksum mismatch")
	}
	if n < fixed {
		return Record{}, errors.New("record shorter than its fixed fields")
	}
	p := b[prefixSize : prefixSize+n]
	rec := Record{
		Epoch:  binary.BigEndian.Uint64(p[0:8]),
		LSN:    binary.BigEndian.Uint64(p[8:16]),
		Prev:   binary.BigEndian.Uint64(p[16:24]),
		format: b[0],
	}
	at := 24
	if b[0] != format1 {
		rec.Stamp = binary.BigEndian.Uint64(p[24:32])
		at = 32
	}
	rec.Op = p[at]
	klen := int(binary.BigEndian.Uint16(p[at+1 : at+3]))
	if fixed+klen > len(p) {
		return Record{}, errors.New("key length past end of record")
	}
	if !(rec.Op == OpPut || rec.Op == OpDelete || (b[0] == format3 && isControl(rec.Op))) {
		return Record{}, fmt.Errorf("unknown op %d in format %d", rec.Op, b[0])
	}
	rec.Key = string(p[fixed : fixed+klen])
	rec.Value = append([]byte(nil), p[fixed+klen:]...)
	return rec, nil
}

// DecodeRecords splits bytes from ReadAfter into records, checking each checksum.
func DecodeRecords(raw []byte) ([]Record, error) {
	var recs []Record
	for len(raw) > 0 {
		if len(raw) < prefixSize {
			return nil, errors.New("records cut short")
		}
		size := prefixSize + int(binary.BigEndian.Uint32(raw[1:5])) + sumSize
		if size > len(raw) {
			return nil, errors.New("records cut short")
		}
		rec, err := decode(raw[:size])
		if err != nil {
			return nil, fmt.Errorf("record %d: %w", len(recs)+1, err)
		}
		recs = append(recs, rec)
		raw = raw[size:]
	}
	return recs, nil
}

func isControl(op byte) bool { return op == OpFreeze || op == OpUnfreeze || op == OpPurge }

// apply puts a record into the map, unless the map already holds a newer version of the
// key: on a leader, commits can finish in any order (ADR-0023). A purge drops its keys
// (no tombstone) unless one was written after the purge; freezes don't touch the map.
// Callers hold the lock.
func (s *Store) apply(rec Record) {
	switch rec.Op {
	case OpFreeze, OpUnfreeze:
		return // log state, kept by noteHead
	case OpPurge:
		keys, _ := DecodeKeys(rec.Value) // checked when written; the record's checksum holds
		for _, k := range keys {
			if e, ok := s.data[k]; ok && e.Version.Less(rec.Version()) {
				delete(s.data, k)
			}
			if h, ok := s.heads[k]; ok && h.LSN < rec.LSN {
				delete(s.heads, k)
			}
		}
		return
	}
	if cur, ok := s.data[rec.Key]; ok && !cur.Version.Less(rec.Version()) {
		return
	}
	e := Entry{Version: rec.Version(), Stamp: rec.Stamp, Deleted: rec.Op == OpDelete}
	if !e.Deleted {
		e.Value = rec.Value
	}
	s.data[rec.Key] = e
}

// cutBack makes the file end at the last good record and positions it for the next append.
func (s *Store) cutBack() error {
	if err := s.f.Truncate(s.end); err != nil {
		return err
	}
	if _, err := s.f.Seek(s.end, io.SeekStart); err != nil {
		return err
	}
	return s.f.Sync()
}

// appendBytes writes whole records and waits until the disk has them (fsync). Callers hold
// the write lock. If the write or the fsync fails, part of it may already be in the file:
// it is cut back to the last good record before the error is returned (ADR-0018).
func (s *Store) appendBytes(b []byte) error {
	if s.broken != nil {
		return s.broken
	}
	_, err := s.f.Write(b)
	if err == nil {
		err = s.f.Sync()
	}
	if err == nil {
		s.end += int64(len(b))
		return nil
	}
	if cerr := s.cutBack(); cerr != nil {
		s.broken = fmt.Errorf("store stopped accepting writes: a write failed (%v) and the log could not be cut back (%v)", err, cerr)
	}
	return err
}

// Write appends the next record of the given epoch to the log, stamped by the store's
// clock, and flushes it, but doesn't apply it: a leader applies only after the write
// commits (ADR-0023), with Apply.
func (s *Store) Write(epoch uint64, op byte, key string, value []byte) (Record, error) {
	rec, _, err := s.WriteVersioned(epoch, op, key, value, WriteOpts{}, nowMillis())
	return rec, err
}

// WriteOpts are a leader write's version rules (ADR-0028).
type WriteOpts struct {
	Stamp       uint64 // a stamp the client sends back (a retry); 0 = the store stamps it
	IfMatch     uint64 // with HasIfMatch: apply only if this is the key's latest stamp
	HasIfMatch  bool
	IfNoneMatch bool // apply only if the key has no live latest record (create only)
}

// WriteVersioned is Write with last-write-wins and conditions, checked and appended under
// one lock so no other write to the key can slip in between. It returns the key's head
// before the write: on ErrSuperseded it is the record that wins, which the leader waits
// to see committed before it answers. nowMs is the leader's physical clock.
func (s *Store) WriteVersioned(epoch uint64, op byte, key string, value []byte, o WriteOpts, nowMs uint64) (Record, Head, error) {
	if len(key) > maxKey || bodyFixed+len(key)+len(value) > maxRecord {
		return Record{}, Head{}, errors.New("record too large")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	head, exists := s.heads[key]
	switch {
	case s.frozenLocked(key):
		return Record{}, head, ErrFrozen // checked under the same lock as the freeze's append
	case o.HasIfMatch && (!exists || head.Stamp != o.IfMatch):
		return Record{}, head, ErrPrecondition
	case o.IfNoneMatch && exists && !head.Deleted:
		return Record{}, head, ErrPrecondition
	}
	stamp := o.Stamp
	if stamp == 0 {
		stamp = max(nowMs<<16, s.clock+1)
	} else if exists && stamp <= head.Stamp {
		s.clock = max(s.clock, stamp) // HLC receive rule, even for a write that loses
		return Record{}, head, ErrSuperseded
	}
	rec, err := s.writeLocked(epoch, stamp, op, key, value)
	return rec, head, err
}

func (s *Store) writeLocked(epoch, stamp uint64, op byte, key string, value []byte) (Record, error) {
	return s.writeFormatLocked(0, epoch, stamp, op, key, value)
}

// writeFormatLocked appends one record in the given format (0: the current put/delete
// format). Callers hold the write lock.
func (s *Store) writeFormatLocked(format byte, epoch, stamp uint64, op byte, key string, value []byte) (Record, error) {
	last, hash := s.lastLocked()
	if epoch < last.Epoch {
		return Record{}, fmt.Errorf("%w: %d < %d", ErrStaleEpoch, epoch, last.Epoch)
	}
	rec := Record{Epoch: epoch, LSN: last.LSN + 1, Prev: hash, Stamp: stamp, Op: op, Key: key,
		Value: append([]byte(nil), value...), format: format} // own copy: the caller may reuse its buffer
	b := rec.encode()
	offset := s.end
	if err := s.appendBytes(b); err != nil {
		return Record{}, err
	}
	s.recs = append(s.recs, meta{offset: offset, epoch: epoch, hash: xxhash.Sum64(b)})
	s.noteHead(rec)
	return rec, nil
}

// noteHead keeps the log state a record changes as soon as it is appended: the clock moves
// past its stamp; a put or delete becomes its key's latest record; a freeze or unfreeze
// changes the frozen sets (a control record's key field is an ID, not an item key).
// Callers hold the lock.
func (s *Store) noteHead(rec Record) {
	s.clock = max(s.clock, rec.Stamp)
	switch rec.Op {
	case OpFreeze:
		s.frozen[rec.Key] = rec.Value
	case OpUnfreeze:
		delete(s.frozen, rec.Key)
	case OpPurge:
		// takes effect when applied (apply)
	default:
		s.heads[rec.Key] = Head{Stamp: rec.Stamp, LSN: rec.LSN, Deleted: rec.Op == OpDelete}
	}
}

// frozenLocked reports whether key is in an active frozen set. Callers hold the lock.
func (s *Store) frozenLocked(key string) bool {
	if s.frozenCheck == nil {
		return false
	}
	for _, desc := range s.frozen {
		if s.frozenCheck(desc, key) {
			return true
		}
	}
	return false
}

// SetFrozenCheck sets how the store tells whether a key is in a frozen set.
func (s *Store) SetFrozenCheck(fc FrozenCheck) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.frozenCheck = fc
}

// Frozen returns the active freezes, ID -> description (a copy).
func (s *Store) Frozen() map[string][]byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string][]byte, len(s.frozen))
	for id, desc := range s.frozen {
		out[id] = append([]byte(nil), desc...)
	}
	return out
}

// WriteControl appends a migration control record (OpFreeze, OpUnfreeze or OpPurge,
// ADR-0033) in format 3, stamped by the store's clock, and flushes it. id names the freeze
// (or the migration, for a purge); value is the frozen set's description, or for a purge
// the keys from EncodeKeys. Like Write it doesn't apply: a freeze or unfreeze counts at
// once (log state), a purge drops its keys when the record is applied (Apply).
func (s *Store) WriteControl(epoch uint64, op byte, id string, value []byte) (Record, error) {
	if !isControl(op) {
		return Record{}, fmt.Errorf("op %d is not a control op", op)
	}
	if op == OpPurge {
		keys, err := DecodeKeys(value)
		if err != nil {
			return Record{}, err
		}
		if len(keys) > MaxPurgeKeys {
			return Record{}, fmt.Errorf("purge of %d keys: at most %d per record", len(keys), MaxPurgeKeys)
		}
	}
	if len(id) > maxKey || bodyFixed+len(id)+len(value) > maxRecord {
		return Record{}, errors.New("record too large")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.writeFormatLocked(format3, epoch, max(nowMillis()<<16, s.clock+1), op, id, value)
}

// Copy is one key's state carried by a migration (ADR-0033): its value or a tombstone, and
// the stamp its source gave it.
type Copy struct {
	Key     string `json:"key"`
	Value   []byte `json:"value,omitempty"`
	Deleted bool   `json:"deleted,omitempty"`
	Stamp   uint64 `json:"stamp"`
}

// Snapshot returns, sorted by key, the keys after `after` that match, whose current entry
// (value or tombstone) was written at or before LSN upto: the state as of that commit
// point. A key rewritten after upto is left out; the log tail from upto carries its newer
// record, which is the one that counts. At most limit entries; more reports whether some
// were left.
func (s *Store) Snapshot(after string, limit int, upto uint64, match func(key string) bool) (out []Copy, more bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	keys := make([]string, 0)
	for k, e := range s.data {
		if k > after && e.Version.LSN <= upto && match(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) > limit {
		keys, more = keys[:limit], true
	}
	for _, k := range keys {
		e := s.data[k]
		out = append(out, Copy{Key: k, Value: e.Value, Deleted: e.Deleted, Stamp: e.Stamp})
	}
	return out, more
}

// ApplyCopies appends, in one write and one fsync, a put or delete for every copy newer
// than the key's latest record here (last-write-wins by stamp, ADR-0028), each with its
// source stamp; a copy that isn't newer is skipped, and the clock moves past every stamp
// either way (the HLC receive rule), so later writes here stamp above copied records. Like
// Write it doesn't apply: the leader applies once the records commit. It returns how many
// were appended and the last LSN (0 if none).
func (s *Store) ApplyCopies(epoch uint64, copies []Copy) (int, uint64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	last, hash := s.lastLocked()
	if epoch < last.Epoch {
		return 0, 0, fmt.Errorf("%w: %d < %d", ErrStaleEpoch, epoch, last.Epoch)
	}
	var buf []byte
	var recs []Record
	var metas []meta
	offset := s.end
	pending := map[string]uint64{} // stamps appended in this batch, by key
	for _, c := range copies {
		if c.Stamp == 0 || len(c.Key) > maxKey || bodyFixed+len(c.Key)+len(c.Value) > maxRecord {
			return 0, 0, fmt.Errorf("copy of %q: bad stamp or too large", c.Key)
		}
		s.clock = max(s.clock, c.Stamp)
		newest := pending[c.Key]
		if h, ok := s.heads[c.Key]; ok {
			newest = max(newest, h.Stamp)
		}
		if c.Stamp <= newest {
			continue // what is here is as new or newer: keep it
		}
		op := OpPut
		value := c.Value
		if c.Deleted {
			op, value = OpDelete, nil
		}
		rec := Record{Epoch: epoch, LSN: last.LSN + 1, Prev: hash, Stamp: c.Stamp, Op: op, Key: c.Key,
			Value: append([]byte(nil), value...)}
		b := rec.encode()
		h := xxhash.Sum64(b)
		metas = append(metas, meta{offset: offset + int64(len(buf)), epoch: epoch, hash: h})
		buf = append(buf, b...)
		recs = append(recs, rec)
		pending[c.Key] = c.Stamp
		last, hash = rec.Version(), h
	}
	if len(buf) == 0 {
		return 0, 0, nil
	}
	if err := s.appendBytes(buf); err != nil {
		return 0, 0, err
	}
	s.recs = append(s.recs, metas...)
	for _, rec := range recs {
		s.noteHead(rec)
	}
	return len(recs), last.LSN, nil
}

// EncodeKeys lays out keys for a purge record: [2 B length][key], repeated.
func EncodeKeys(keys []string) ([]byte, error) {
	var b []byte
	for _, k := range keys {
		if len(k) > maxKey {
			return nil, errors.New("key too long")
		}
		b = binary.BigEndian.AppendUint16(b, uint16(len(k)))
		b = append(b, k...)
	}
	return b, nil
}

// DecodeKeys reads what EncodeKeys wrote.
func DecodeKeys(b []byte) ([]string, error) {
	var keys []string
	for len(b) > 0 {
		if len(b) < 2 {
			return nil, errors.New("key list cut short")
		}
		n := int(binary.BigEndian.Uint16(b))
		if 2+n > len(b) {
			return nil, errors.New("key list cut short")
		}
		keys = append(keys, string(b[2:2+n]))
		b = b[2+n:]
	}
	return keys, nil
}

// Head returns the key's latest record in the log, committed or not.
func (s *Store) Head(key string) (Head, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	h, ok := s.heads[key]
	return h, ok
}

// Clock returns the highest stamp in the log.
func (s *Store) Clock() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.clock
}

// nowMillis is the physical clock in Unix milliseconds.
func nowMillis() uint64 { return uint64(time.Now().UnixMilli()) }

// Apply makes a written record visible to reads (see Write).
func (s *Store) Apply(rec Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.apply(rec)
}

// Replicate appends records received from the leader (bytes from its ReadAfter) and
// applies them. Each record's checksum and hash link are checked first; records the log
// already has are skipped. All of them are flushed with one fsync.
func (s *Store) Replicate(raw []byte) error {
	recs, err := DecodeRecords(raw)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	last, hash := s.lastLocked()
	var buf []byte
	var added []meta
	offset := s.end
	for i, rec := range recs {
		if rec.LSN <= last.LSN {
			continue // already have it
		}
		if rec.LSN != last.LSN+1 {
			return fmt.Errorf("%w: LSN %d after %d", ErrGap, rec.LSN, last.LSN)
		}
		if rec.Prev != hash || rec.Epoch < last.Epoch {
			return fmt.Errorf("%w at LSN %d", ErrBrokenChain, rec.LSN)
		}
		b := recs[i].encode() // identical to the leader's bytes: same fields, same layout
		h := xxhash.Sum64(b)
		added = append(added, meta{offset: offset + int64(len(buf)), epoch: rec.Epoch, hash: h})
		buf = append(buf, b...)
		last, hash = rec.Version(), h
	}
	if len(buf) == 0 {
		return nil
	}
	if err := s.appendBytes(buf); err != nil {
		return err
	}
	s.recs = append(s.recs, added...)
	for _, rec := range recs[len(recs)-len(added):] {
		s.noteHead(rec)
		s.apply(rec)
	}
	return nil
}

// ReadAfter returns the bytes of up to max records with an LSN above lsn, and how many.
func (s *Store) ReadAfter(lsn uint64, max int) ([]byte, int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if lsn >= uint64(len(s.recs)) || max <= 0 {
		return nil, 0, nil
	}
	from := s.recs[lsn].offset
	upto := uint64(len(s.recs))
	if lsn+uint64(max) < upto {
		upto = lsn + uint64(max)
	}
	to := s.end
	if upto < uint64(len(s.recs)) {
		to = s.recs[upto].offset
	}
	b := make([]byte, to-from)
	if _, err := s.rf.ReadAt(b, from); err != nil {
		return nil, 0, err
	}
	return b, int(upto - lsn), nil
}

// Size returns the log's length in bytes.
func (s *Store) Size() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.end
}

// Last returns the version and hash of the last record (zeros for an empty log).
func (s *Store) Last() (Version, uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastLocked()
}

func (s *Store) lastLocked() (Version, uint64) {
	n := len(s.recs)
	if n == 0 {
		return Version{}, 0
	}
	return Version{s.recs[n-1].epoch, uint64(n)}, s.recs[n-1].hash
}

// HashAt returns the hash of the record with the given LSN (0 for LSN 0) and whether the
// log has it. A follower's last record is in this log only if both match.
func (s *Store) HashAt(lsn uint64) (uint64, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if lsn == 0 {
		return 0, true
	}
	if lsn > uint64(len(s.recs)) {
		return 0, false
	}
	return s.recs[lsn-1].hash, true
}

// LastLSNOfEpoch returns the LSN of the last record written in an epoch up to and
// including epoch: where a returning replica of that epoch must cut its log (ADR-0023).
func (s *Store) LastLSNOfEpoch(epoch uint64) uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	// Epochs never decrease along the log, so the records of epochs <= epoch are a prefix.
	return uint64(sort.Search(len(s.recs), func(i int) bool { return s.recs[i].epoch > epoch }))
}

// TruncateAfter cuts the log back so that lsn is its last record, and rebuilds the map
// from what remains. Used when a returning replica holds records the leader doesn't.
func (s *Store) TruncateAfter(lsn uint64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if lsn >= uint64(len(s.recs)) {
		return nil
	}
	s.end = s.recs[lsn].offset
	if err := s.cutBack(); err != nil {
		return err
	}
	_, err := s.replay(io.NewSectionReader(s.rf, 0, s.end), s.end)
	return err
}

// Put writes and applies a value at once, in the log's current epoch. For stores that
// aren't replicated (the coordinator's registry). It returns after the change is on disk.
func (s *Store) Put(key string, value []byte) error {
	if len(key) > maxKey || bodyFixed+len(key)+len(value) > maxRecord {
		return errors.New("record too large")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	last, _ := s.lastLocked()
	rec, err := s.writeLocked(last.Epoch, max(nowMillis()<<16, s.clock+1), OpPut, key, value)
	if err != nil {
		return err
	}
	s.apply(rec)
	return nil
}

// Delete removes key and reports whether it existed. A missing key writes nothing.
func (s *Store) Delete(key string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.data[key]; !ok || e.Deleted {
		return false, nil
	}
	last, _ := s.lastLocked()
	rec, err := s.writeLocked(last.Epoch, max(nowMillis()<<16, s.clock+1), OpDelete, key, nil)
	if err != nil {
		return false, err
	}
	s.apply(rec)
	return true, nil
}

// Get returns the value for key and whether it exists (a tombstone doesn't).
func (s *Store) Get(key string) ([]byte, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.data[key]
	if !ok || e.Deleted {
		return nil, false
	}
	return e.Value, true
}

// Lookup returns the key's entry, tombstones included, with its version.
func (s *Store) Lookup(key string) (Entry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.data[key]
	return e, ok
}

// Keys returns every live key (for listing tables; not used on hot paths).
func (s *Store) Keys() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	keys := make([]string, 0, len(s.data))
	for k, e := range s.data {
		if !e.Deleted {
			keys = append(keys, k)
		}
	}
	return keys
}

// List returns, sorted by key, the live entries whose key starts with prefix and comes
// after `after`: at most limit, and whether more follow (item listing, ADR-0042). Like
// Snapshot it walks the whole map, which is fine at this store's size. On a leader the map
// holds committed records only, so a listing never shows a write that may still be lost.
func (s *Store) List(prefix, after string, limit int) (out []Copy, more bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var keys []string
	for k, e := range s.data {
		if !e.Deleted && k > after && strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) > limit {
		keys, more = keys[:limit], true
	}
	for _, k := range keys {
		e := s.data[k]
		out = append(out, Copy{Key: k, Value: e.Value, Stamp: e.Stamp})
	}
	return out, more
}

// KeysWhere returns every key in the map that matches, tombstones included, sorted (a
// purge's list, ADR-0033).
func (s *Store) KeysWhere(match func(key string) bool) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var keys []string
	for k := range s.data {
		if match(k) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

// Len returns the number of live keys.
func (s *Store) Len() int {
	return len(s.Keys())
}

// Close flushes and closes the log.
func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.f.Close()
	s.rf.Close()
	return err
}
