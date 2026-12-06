package main

import (
	"bufio"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SysSampler 每 2 秒采一次 CPU / 网络，保留最近 60 个点用于画曲线。
// 平台钩子：非 Windows 平台保持 nil，走下面的 /proc、/sys 解析
var (
	platMem     func() map[string]any
	platUptime  func() float64
	platBattery func() (BatteryInfo, bool)
	platCPU     func() (idle, total uint64, ok bool)
	platNet     func() (rx, tx uint64, ok bool)
	platDisks   func() []DiskInfo
)
type SysSampler struct {
	mu sync.RWMutex

	cpuPct  float64
	cpuHist []float64

	inBps, outBps   float64
	inHist, outHist []float64

	prevCPUIdle, prevCPUTotal uint64
	prevRx, prevTx            uint64
	prevAt                    time.Time
}

func NewSysSampler() *SysSampler {
	s := &SysSampler{
		cpuHist: make([]float64, 0, 60),
		inHist:  make([]float64, 0, 60),
		outHist: make([]float64, 0, 60),
	}
	s.sample() // 先采一次，建立基线
	return s
}

func (s *SysSampler) Start() {
	go func() {
		t := time.NewTicker(2 * time.Second)
		for range t.C {
			s.sample()
		}
	}()
}

func (s *SysSampler) sample() {
	idle, total := readCPU()
	rx, tx := readNet()

	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	if s.prevCPUTotal > 0 && total > s.prevCPUTotal {
		dt := float64(total - s.prevCPUTotal)
		di := float64(idle - s.prevCPUIdle)
		if dt > 0 {
			s.cpuPct = clamp((dt-di)/dt*100, 0, 100)
		}
	}
	if !s.prevAt.IsZero() {
		secs := now.Sub(s.prevAt).Seconds()
		if secs > 0 {
			if rx >= s.prevRx {
				s.inBps = float64(rx-s.prevRx) / secs
			}
			if tx >= s.prevTx {
				s.outBps = float64(tx-s.prevTx) / secs
			}
		}
	}
	s.prevCPUIdle, s.prevCPUTotal = idle, total
	s.prevRx, s.prevTx = rx, tx
	s.prevAt = now

	s.cpuHist = push(s.cpuHist, s.cpuPct)
	s.inHist = push(s.inHist, s.inBps)
	s.outHist = push(s.outHist, s.outBps)
}

func push(h []float64, v float64) []float64 {
	h = append(h, v)
	if len(h) > 60 {
		h = h[len(h)-60:]
	}
	return h
}

func clamp(v, lo, hi float64) float64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func readCPU() (idle, total uint64) {
	if platCPU != nil {
		if i, tt, ok := platCPU(); ok {
			return i, tt
		}
	}
	f, err := os.Open("/proc/stat")
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() {
		return 0, 0
	}
	fields := strings.Fields(sc.Text())
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0
	}
	var sum uint64
	for i, v := range fields[1:] {
		n, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			continue
		}
		sum += n
		if i == 3 || i == 4 { // idle + iowait
			idle += n
		}
	}
	return idle, sum
}

func readNet() (rx, tx uint64) {
	if platNet != nil {
		if r, t, ok := platNet(); ok {
			return r, t
		}
	}
	f, err := os.Open("/proc/net/dev")
	if err != nil {
		return 0, 0
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		idx := strings.Index(line, ":")
		if idx < 0 {
			continue
		}
		name := strings.TrimSpace(line[:idx])
		if name == "lo" || name == "" {
			continue
		}
		fields := strings.Fields(line[idx+1:])
		if len(fields) < 9 {
			continue
		}
		r, _ := strconv.ParseUint(fields[0], 10, 64)
		t, _ := strconv.ParseUint(fields[8], 10, 64)
		rx += r
		tx += t
	}
	return rx, tx
}

type DiskInfo struct {
	Mount   string  `json:"mount"`
	Total   uint64  `json:"total"`
	Used    uint64  `json:"used"`
	Free    uint64  `json:"free"`
	Percent float64 `json:"percent"`
}


func readMem() map[string]any {
	if platMem != nil {
		if m := platMem(); m != nil {
			return m
		}
	}
	out := map[string]any{}
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return out
	}
	defer f.Close()
	vals := map[string]uint64{}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		parts := strings.Fields(sc.Text())
		if len(parts) < 2 {
			continue
		}
		n, err := strconv.ParseUint(parts[1], 10, 64)
		if err != nil {
			continue
		}
		vals[strings.TrimSuffix(parts[0], ":")] = n * 1024
	}
	total := vals["MemTotal"]
	avail := vals["MemAvailable"]
	used := uint64(0)
	if total >= avail {
		used = total - avail
	}
	out["total"] = total
	out["used"] = used
	out["free"] = avail
	if total > 0 {
		out["percent"] = float64(used) / float64(total) * 100
	}
	out["swap_total"] = vals["SwapTotal"]
	if vals["SwapTotal"] > vals["SwapFree"] {
		out["swap_used"] = vals["SwapTotal"] - vals["SwapFree"]
	}
	return out
}

func readLoad() []float64 {
	b, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return []float64{0, 0, 0}
	}
	fields := strings.Fields(string(b))
	res := make([]float64, 0, 3)
	for i := 0; i < 3 && i < len(fields); i++ {
		v, _ := strconv.ParseFloat(fields[i], 64)
		res = append(res, v)
	}
	for len(res) < 3 {
		res = append(res, 0)
	}
	return res
}

func readUptime() float64 {
	if platUptime != nil {
		if v := platUptime(); v > 0 {
			return v
		}
	}
	b, err := os.ReadFile("/proc/uptime")
	if err != nil {
		return 0
	}
	fields := strings.Fields(string(b))
	if len(fields) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(fields[0], 64)
	return v
}

// ---------------- 网卡明细 ----------------

type NetInfo struct {
	Name  string `json:"name"`
	State string `json:"state"`
	Speed int    `json:"speed"` // Mbps，-1 表示未知（无线/未插线）
	MAC   string `json:"mac"`
	IPv4  string `json:"ipv4"`
	Rx    uint64 `json:"rx"`
	Tx    uint64 `json:"tx"`
}

func skipIface(n string) bool {
	if n == "lo" {
		return true
	}
	for _, p := range []string{"docker", "veth", "br-", "virbr", "tun", "tap", "wg"} {
		if strings.HasPrefix(n, p) {
			return true
		}
	}
	return false
}

func readNetDetail() []NetInfo {
	rxmap, txmap := map[string]uint64{}, map[string]uint64{}
	if f, err := os.Open("/proc/net/dev"); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line := sc.Text()
			idx := strings.Index(line, ":")
			if idx < 0 {
				continue
			}
			name := strings.TrimSpace(line[:idx])
			fields := strings.Fields(line[idx+1:])
			if len(fields) < 9 {
				continue
			}
			r, _ := strconv.ParseUint(fields[0], 10, 64)
			t, _ := strconv.ParseUint(fields[8], 10, 64)
			rxmap[name], txmap[name] = r, t
		}
		f.Close()
	}

	ifaces, _ := net.Interfaces()
	out := make([]NetInfo, 0, len(ifaces))
	for _, ifi := range ifaces {
		if skipIface(ifi.Name) {
			continue
		}
		info := NetInfo{
			Name:  ifi.Name,
			MAC:   ifi.HardwareAddr.String(),
			State: strings.TrimSpace(readFileStr("/sys/class/net/" + ifi.Name + "/operstate")),
		}
		if s := strings.TrimSpace(readFileStr("/sys/class/net/" + ifi.Name + "/speed")); s != "" {
			if v, err := strconv.Atoi(s); err == nil {
				info.Speed = v
			}
		} else {
			info.Speed = -1
		}
		addrs, _ := ifi.Addrs()
		for _, a := range addrs {
			if ipnet, ok := a.(*net.IPNet); ok && ipnet.IP.To4() != nil {
				info.IPv4 = ipnet.IP.String()
				break
			}
		}
		info.Rx, info.Tx = rxmap[ifi.Name], txmap[ifi.Name]
		out = append(out, info)
	}
	return out
}

// ---------------- 电池 ----------------

type BatteryInfo struct {
	Present  bool    `json:"present"`
	// Kind 电源信息的来源：battery=有电池，ac=只有市电（无电池设备），none=系统没提供
	Kind     string  `json:"kind"`
	Percent  int     `json:"percent"`
	Status   string  `json:"status"` // Charging / Discharging / Full / Not charging
	ACOnline bool    `json:"ac_online"`
	PowerW   float64 `json:"power_w"`
	EnergyWh float64 `json:"energy_wh"`
	VoltageV float64 `json:"voltage_v"`
	Health   string  `json:"health"`
}

func readFileStr(p string) string {
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return string(b)
}

func readUintFile(p string) (uint64, bool) {
	s := strings.TrimSpace(readFileStr(p))
	if s == "" {
		return 0, false
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func readBattery() BatteryInfo {
	if platBattery != nil {
		if b, ok := platBattery(); ok {
			if b.Kind == "" {
				b.Kind = "battery" // 平台实现返回的只可能是电池信息
			}
			return b
		}
	}
	// 默认 none：/sys/class/power_supply 不存在或为空时，
	// 说明内核根本没暴露电源设备（虚拟机、部分迷你主机就是这样），
	// 前端据此显示「无电源设备」，而不是误导性的「未检测到电池」。
	b := BatteryInfo{Kind: "none"}
	entries, err := os.ReadDir("/sys/class/power_supply")
	if err != nil {
		return b
	}
	for _, e := range entries {
		base := "/sys/class/power_supply/" + e.Name()
		typ := strings.TrimSpace(readFileStr(base + "/type"))
		switch typ {
		case "Mains", "USB", "USB_C":
			if b.Kind == "none" {
				b.Kind = "ac" // 有市电节点但没有电池 → 无电池设备
			}
			if v, ok := readUintFile(base + "/online"); ok && v == 1 {
				b.ACOnline = true
			}
		case "Battery":
			if b.Present {
				continue
			}
			b.Present = true
			b.Kind = "battery"
			b.Status = strings.TrimSpace(readFileStr(base + "/status"))
			b.Health = strings.TrimSpace(readFileStr(base + "/health"))
			if v, ok := readUintFile(base + "/capacity"); ok {
				b.Percent = int(v)
			}
			if v, ok := readUintFile(base + "/power_now"); ok {
				b.PowerW = float64(v) / 1e6
			}
			if v, ok := readUintFile(base + "/energy_now"); ok {
				b.EnergyWh = float64(v) / 1e6
			} else if v, ok := readUintFile(base + "/charge_now"); ok {
				// µAh × µV → µWh
				if volt, ok2 := readUintFile(base + "/voltage_now"); ok2 {
					b.EnergyWh = float64(v) * float64(volt) / 1e12
				}
			}
			if v, ok := readUintFile(base + "/voltage_now"); ok {
				b.VoltageV = float64(v) / 1e6
			}
		}
	}
	return b
}

// Snapshot 返回给前端的一整包系统状态
func (s *SysSampler) Snapshot() map[string]any {
	s.mu.RLock()
	cpu := s.cpuPct
	cpuHist := append([]float64(nil), s.cpuHist...)
	in, out := s.inBps, s.outBps
	inHist := append([]float64(nil), s.inHist...)
	outHist := append([]float64(nil), s.outHist...)
	s.mu.RUnlock()

	host, _ := os.Hostname()
	disks := []DiskInfo{}
	if platDisks != nil {
		disks = platDisks()
	} else {
		if d := diskStat("/", "/host"); d.Total > 0 {
			disks = append(disks, d)
		}
		if d := diskStat("/data", "/strm"); d.Total > 0 {
			disks = append(disks, d)
		}
	}

	return map[string]any{
		"hostname": host,
		"uptime":   readUptime(),
		"load":     readLoad(),
		"cpu":      map[string]any{"percent": cpu, "history": cpuHist},
		"mem":      readMem(),
		"disk":     disks,
		"battery":  readBattery(),
		"nets":     readNetDetail(),
		"net": map[string]any{
			"in_bps": in, "out_bps": out,
			"in_history": inHist, "out_history": outHist,
		},
	}
}
