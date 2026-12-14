package main

import (
	"os"
	goruntime "runtime"
	"strconv"
	"strings"
)

// boardCores is how many cores the board has, from /sys/devices/system/cpu/present ("0-7"), not
// runtime.NumCPU: that is the process's affinity when it started, and TECHO5 narrows its interface to
// the fast cores while a finger is on the screen, so a browser started then would count four on the
// Show 8 2nd gen's eight. NumCPU is the fallback when the file cannot be read.
func boardCores() int {
	b, err := os.ReadFile("/sys/devices/system/cpu/present")
	if err == nil {
		if n := countCPUList(strings.TrimSpace(string(b))); n > 0 {
			return n
		}
	}
	return goruntime.NumCPU()
}

// countCPUList counts the CPUs in a kernel CPU list ("0-3,6,8-9"), 0 if it does not parse.
func countCPUList(s string) int {
	n := 0
	for _, part := range strings.Split(s, ",") {
		lo, hi, isRange := strings.Cut(part, "-")
		a, err := strconv.Atoi(lo)
		if err != nil || a < 0 {
			return 0
		}
		b := a
		if isRange {
			if b, err = strconv.Atoi(hi); err != nil || b < a {
				return 0
			}
		}
		n += b - a + 1
	}
	return n
}
