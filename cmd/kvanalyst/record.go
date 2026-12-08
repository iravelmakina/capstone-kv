package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// saveRun writes the run record (ADR-0043 point 7) to dir/<id>.json, readable by the owner
// only: it holds item values. dir is git-ignored (analyst/runs).
func saveRun(dir string, run *Run) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(run, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, run.ID+".json"), b, 0o600)
}
