//go:build !linux

package app

// systemCPU has nothing to read: only /proc/stat gives the machine's total.
func systemCPU() cpuSample { return cpuSample{} }
