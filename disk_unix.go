//go:build !windows

package main

import "syscall"

func diskStat(mount, path string) DiskInfo {
	var st syscall.Statfs_t
	d := DiskInfo{Mount: mount}
	if err := syscall.Statfs(path, &st); err != nil {
		return d
	}
	total := st.Blocks * uint64(st.Bsize)
	free := st.Bavail * uint64(st.Bsize)
	used := total - free
	d.Total, d.Free, d.Used = total, free, used
	if total > 0 {
		d.Percent = float64(used) / float64(total) * 100
	}
	return d
}
