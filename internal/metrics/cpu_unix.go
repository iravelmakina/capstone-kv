//go:build unix

package metrics

import "syscall"

// processCPUSeconds is the CPU time this process has used, user plus system, as the kernel
// counts it (ADR-0039): comparable with CloudWatch's CPUUtilization and with top.
func processCPUSeconds() float64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	sec := func(tv syscall.Timeval) float64 { return float64(tv.Sec) + float64(tv.Usec)/1e6 }
	return sec(ru.Utime) + sec(ru.Stime)
}
