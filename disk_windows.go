//go:build windows

package main

import (
	"syscall"
	"unsafe"
)

var (
	kernel32                 = syscall.NewLazyDLL("kernel32.dll")
	procGetDiskFreeSpaceExW  = kernel32.NewProc("GetDiskFreeSpaceExW")
	procGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")
	procGetTickCount64       = kernel32.NewProc("GetTickCount64")
	procGetSystemPowerStatus = kernel32.NewProc("GetSystemPowerStatus")
	procGetSystemTimes       = kernel32.NewProc("GetSystemTimes")
)

type memStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

type powerStatus struct {
	ACLineStatus   byte
	BatteryFlag    byte
	BatteryLife    byte
	Reserved1      byte
	BatteryLifeSec uint32
	Reserved2      uint32
}

// diskStat 用 GetDiskFreeSpaceExW 取磁盘容量。
// Windows 上 mount 和 path 一般是同一个盘符路径。
func diskStat(mount, path string) DiskInfo {
	d := DiskInfo{Mount: mount}
	if path == "" {
		path = mount
	}
	if path == "" {
		path = "C:\\"
	}
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return d
	}
	var freeAvail, total, totalFree uint64
	r, _, _ := procGetDiskFreeSpaceExW.Call(
		uintptr(unsafe.Pointer(p)),
		uintptr(unsafe.Pointer(&freeAvail)),
		uintptr(unsafe.Pointer(&total)),
		uintptr(unsafe.Pointer(&totalFree)),
	)
	if r == 0 || total == 0 {
		return d
	}
	d.Total = total
	d.Free = totalFree
	d.Used = total - totalFree
	d.Percent = float64(d.Used) / float64(d.Total) * 100
	return d
}

// winMem 用 GlobalMemoryStatusEx 读物理内存
func winMem() map[string]any {
	st := memStatusEx{}
	st.Length = uint32(unsafe.Sizeof(st))
	r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&st)))
	if r == 0 || st.TotalPhys == 0 {
		return nil
	}
	used := st.TotalPhys - st.AvailPhys
	swapTotal := st.TotalPageFile
	swapUsed := uint64(0)
	if st.TotalPageFile >= st.AvailPageFile {
		swapUsed = st.TotalPageFile - st.AvailPageFile
	}
	return map[string]any{
		"total":      st.TotalPhys,
		"used":       used,
		"free":       st.AvailPhys,
		"percent":    float64(used) / float64(st.TotalPhys) * 100,
		"swap_total": swapTotal,
		"swap_used":  swapUsed,
	}
}

// winUptime 用 GetTickCount64 算开机时长（秒）
func winUptime() float64 {
	r, _, _ := procGetTickCount64.Call()
	if r == 0 {
		return 0
	}
	return float64(uint64(r)) / 1000
}

// winBattery 用 GetSystemPowerStatus 读电池
func winBattery() (BatteryInfo, bool) {
	st := powerStatus{}
	r, _, _ := procGetSystemPowerStatus.Call(uintptr(unsafe.Pointer(&st)))
	if r == 0 || st.BatteryFlag == 128 { // 128 = 无电池
		return BatteryInfo{}, false
	}
	b := BatteryInfo{Present: true}
	b.ACOnline = st.ACLineStatus == 1
	if st.BatteryLife <= 100 {
		b.Percent = int(st.BatteryLife)
	}
	// BatteryFlag: 1=高 2=低 4=严重 8=充电中 128=无电池
	charging := st.BatteryFlag&8 != 0
	switch {
	case b.ACOnline && charging:
		b.Status = "Charging"
	case b.ACOnline:
		b.Status = "Not charging"
	default:
		b.Status = "Discharging"
	}
	return b, true
}

// winCPU 用 GetSystemTimes 累加值算使用率（语义与 /proc/stat 一致）
func winCPU() (idle, total uint64, ok bool) {
	var idleTime, kernelTime, userTime syscall.Filetime
	r, _, _ := procGetSystemTimes.Call(
		uintptr(unsafe.Pointer(&idleTime)),
		uintptr(unsafe.Pointer(&kernelTime)),
		uintptr(unsafe.Pointer(&userTime)),
	)
	if r == 0 {
		return 0, 0, false
	}
	ft := func(x syscall.Filetime) uint64 {
		return uint64(x.HighDateTime)<<32 | uint64(x.LowDateTime)
	}
	// kernel 时间里已经包含 idle，所以总时间是 kernel + user
	return ft(idleTime), ft(kernelTime) + ft(userTime), true
}

var (
	procGetLogicalDrives = kernel32.NewProc("GetLogicalDrives")
	procGetDriveTypeW    = kernel32.NewProc("GetDriveTypeW")
	iphlpapi             = syscall.NewLazyDLL("iphlpapi.dll")
	procGetIfTable       = iphlpapi.NewProc("GetIfTable")
)

// winDisks 枚举所有固定磁盘（本地盘），逐个取容量
func winDisks() []DiskInfo {
	out := []DiskInfo{}
	mask, _, _ := procGetLogicalDrives.Call()
	for i := 0; i < 26; i++ {
		if mask&(1<<uint(i)) == 0 {
			continue
		}
		letter := string(rune('A'+i)) + ":\\"
		p, err := syscall.UTF16PtrFromString(letter)
		if err != nil {
			continue
		}
		// DRIVE_FIXED = 3
		dt, _, _ := procGetDriveTypeW.Call(uintptr(unsafe.Pointer(p)))
		if dt != 3 {
			continue
		}
		d := diskStat(letter, letter)
		if d.Total > 0 {
			out = append(out, d)
		}
	}
	return out
}

// winNet 用 GetIfTable 累加各网卡的收发字节（累计值，速率由采样器算差）
func winNet() (rx, tx uint64, ok bool) {
	var size uint32
	procGetIfTable.Call(0, uintptr(unsafe.Pointer(&size)), 0)
	if size == 0 {
		return 0, 0, false
	}
	buf := make([]byte, size)
	r, _, _ := procGetIfTable.Call(
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(unsafe.Pointer(&size)),
		0,
	)
	if r != 0 {
		return 0, 0, false
	}
	num := *(*uint32)(unsafe.Pointer(&buf[0]))
	// MIB_IFTABLE = DWORD 条目数 + N 个 MIB_IFROW（每个 860 字节，4 字节对齐）
	const rowSize = 860
	base := 4
	for i := 0; i < int(num); i++ {
		off := base + i*rowSize
		if off+rowSize > len(buf) {
			break
		}
		row := buf[off : off+rowSize]
		in := *(*uint32)(unsafe.Pointer(&row[552]))
		out := *(*uint32)(unsafe.Pointer(&row[556]))
		rx += uint64(in)
		tx += uint64(out)
	}
	return rx, tx, true
}
