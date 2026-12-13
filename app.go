package main

import (
	"net/http"
	"sync"
	"time"
)

type App struct {
	cfgPath string

	mu      sync.RWMutex
	cfg     *Config
	logs    []string
	startAt time.Time

	jobMu     sync.Mutex
	running   bool
	lastRun   time.Time
	lastStat  GenStat
	lastErr   string
	progress  string
	watchFail int // 连续失败次数，用于指数退避

	// 调度器唤醒：配置保存后立即重新计算下一次执行时间
	schedWake chan struct{}

	// pickcode -> 文件名，用于播放日志；生成时写入，随配置目录持久化
	idxMu sync.RWMutex
	idx   map[string]string

	// 播放日志去重：key = pickcode|客户端IP，避免播放器探测连接刷屏
	playMu   sync.Mutex
	playSeen map[string]time.Time

	// 令牌刷新节流
	lastTokenRefresh time.Time

	// 播放限流
	limiter *playLimiter

	// 单元测试里关掉日志落盘，避免异步写文件与 TempDir 清理打架
	noFileLog bool

	// 直链缓存：key = pickcode|UA，避免同一玩家重复签发
	linkMu    sync.Mutex
	linkCache map[string]cachedLink

	// 已记录过「开始播放」的条目：itemID|IP -> 时间。
	// PlaybackInfo 一到就记开始，会话事件再来时不重复记。
	logCleanMu   sync.Mutex
	lastLogClean time.Time
	// 增量同步「无新事件」日志的节流时间
	lastWatchQuietLog time.Time

	// 反代：封面/背景图请求的上游错误聚合（每分钟一条）
	upMu       sync.Mutex
	upImgCount int
	upImgCode  int
	upImgTimer bool

	startMu   sync.Mutex
	startSeen map[string]time.Time

	// 设备信息缓存：token / IP -> 「客户端 · 设备」。
	// 有些客户端只在登录时报一次设备名，会话请求里不带，靠这个兜底。
	devMu     sync.Mutex
	devByID   map[string]string
	devByItem map[string]devEntry

	// 正在预取的目录，避免连续点播时重复触发
	prefetchMu  sync.Mutex
	prefetching map[string]bool

	// pickcode -> 所在目录，用于播放后预取同目录的其它集
	dirMu  sync.RWMutex
	dirIdx map[string][]string

	// strm 归属：路径 -> 生成任务指纹，prune 只删自己的产物
	ownersMu sync.Mutex
	owners   map[string]string

	// Emby 播放反代
	proxyMu    sync.Mutex
	proxySrvs  map[string]*http.Server
	proxyKey   string // 当前反代参数指纹，没变就不重启
	proxyCache map[string]proxyItem

	// 登录会话与失败封禁（方案 B）
	sess *sessionStore
	bans *banStore

	// 路径型播放：hash → 网盘路径（配合 /p/<hash> 使用）
	phMu    sync.RWMutex
	phIndex map[string]pathRef

	// 增量同步：目录 cid → 相对路径缓存
	lifeMu   sync.Mutex
	lifeDirs map[string]string

	// 媒体库封面生成
	coverMu      sync.Mutex
	coverRunning bool

	// 目录级 cid 缓存：路径 → 115 目录 id（播放解析时跳过已知层级）
	dirCidMu   sync.RWMutex
	dirCid     map[string]string
	dirCidRoot string

	progressPct int // 0-100，仅用于界面进度条

	sys *SysSampler
}

// wakeScheduler 通知调度循环重新计算下一次执行时间（配置保存后调用）
func (a *App) wakeScheduler() {
	if a.schedWake == nil {
		return
	}
	select {
	case a.schedWake <- struct{}{}:
	default:
	}
}

func (a *App) snapshot() *Config {
	a.mu.RLock()
	defer a.mu.RUnlock()
	c := *a.cfg
	// 深拷贝切片：后台会在写锁内原地改凭据元素（扫码写入、token 轮换），
	// 浅拷贝会让锁外的读者和写者共享同一个底层数组，产生数据竞争。
	if len(a.cfg.Cookies) > 0 {
		c.Cookies = append([]CookieEntry(nil), a.cfg.Cookies...)
	}
	if len(a.cfg.Emby.Servers) > 0 {
		c.Emby.Servers = append([]EmbyServer(nil), a.cfg.Emby.Servers...)
	}
	return &c
}

func (a *App) setProgress(s string) {
	a.jobMu.Lock()
	a.progress = s
	a.jobMu.Unlock()
}

// setProgressPct 更新界面进度百分比（0-100）
func (a *App) setProgressPct(n int) {
	if n < 0 {
		n = 0
	}
	if n > 100 {
		n = 100
	}
	a.jobMu.Lock()
	a.progressPct = n
	a.jobMu.Unlock()
}

// ---------------------------------------------------------------- HTTP

// checkToken 校验播放令牌；关闭校验或未设置令牌时直接放行
func (a *App) checkToken(cfg *Config, r *http.Request) bool {
	if cfg.Auth.NoToken || cfg.Auth.Token == "" {
		return true
	}
	return r.URL.Query().Get("k") == cfg.Auth.Token
}

// handleStream 反代播放：115 的 CDN 要求 115.com 域的 cookie，
// 播放器拿不到，所以必须由网关带上 cookie 取流并转发（支持 Range）。
// shouldLogPlay 同一客户端对同一文件的重复请求，窗口期内只记一条
func (a *App) shouldLogPlay(kind, pc, ip string, win time.Duration) bool {
	key := kind + "|" + pc + "|" + ip
	now := time.Now()
	a.playMu.Lock()
	defer a.playMu.Unlock()
	if a.playSeen == nil {
		a.playSeen = map[string]time.Time{}
	}
	if t, ok := a.playSeen[key]; ok && now.Sub(t) < win {
		return false
	}
	a.playSeen[key] = now
	if len(a.playSeen) > 512 { // 简单的容量控制
		for k, t := range a.playSeen {
			if now.Sub(t) > 10*time.Minute {
				delete(a.playSeen, k)
			}
		}
	}
	return true
}
