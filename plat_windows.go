//go:build windows

package main

// Windows 上 /proc、/sys 不存在，这些项改用 Win32 API
func init() {
	platMem = winMem
	platUptime = winUptime
	platBattery = winBattery
	platCPU = winCPU
	platNet = winNet
	platDisks = winDisks
}
