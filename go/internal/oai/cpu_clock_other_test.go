//go:build !linux && !race

package oai

import (
	"testing"
	"time"
)

var cpuClockStart = time.Now()

// threadCPU is the wall clock on a system other than Linux, where the CI and
// the deployments run (cpu_clock_linux_test.go).
func threadCPU(*testing.T) time.Duration { return time.Since(cpuClockStart) }
