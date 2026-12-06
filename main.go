package main

import (
	"errors"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func main() {
	args := os.Args[1:]
	for _, a := range args {
		if a == "-healthcheck" || a == "--healthcheck" {
			os.Exit(healthcheck())
		}
	}

	cfgPath := "/app/config.json"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cfgPath = args[0]
	}
	cfg, err := loadConfig(cfgPath)
	if cfg.Strm.OutDir != "" {
		localRoot = cfg.Strm.OutDir
	}
	// 容器/飞牛部署时可用 PORT 环境变量覆盖监听端口
	if v := strings.TrimSpace(os.Getenv("PORT")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n < 65536 {
			cfg.HTTP.Port = n
		}
	}
	if err != nil {
		log.Fatalf("读取配置失败 %s: %v", cfgPath, err)
	}
	app := &App{cfgPath: cfgPath, cfg: cfg, startAt: time.Now()}
	app.limiter = newPlayLimiter()
	// 登录会话（内存态）与失败封禁（落盘 bans.json，重启不清零）
	app.sess = newSessionStore()
	app.bans = newBanStore(filepath.Dir(cfgPath))
	authStop := make(chan struct{})
	app.bans.startFlusher(authStop)
	app.sess.startSweeper(authStop)
	app.loadIndex()
	app.loadOwners()
	app.loadDevices()
	app.sys = NewSysSampler()
	app.sys.Start()
	app.logf("影视管理平台启动，配置 %s", cfgPath)
	app.applyEmbyProxy()

	// 后台每 5 分钟检查一次开放平台令牌，临近过期主动续期，
	// 避免播放中途过期导致 401。
	go func() {
		t := time.NewTicker(5 * time.Minute)
		defer t.Stop()
		for range t.C {
			c := app.snapshot()
			if !c.HasOpenToken() || c.Open.Invalid {
				continue
			}
			app.ensureOpenToken("")
		}
	}()

	// 两条同步通道并行工作：
	//   实时监控 → 每隔 N 秒扫一次，有变化才生成
	//   定时生成 → 到点必跑一次全量生成
	// 两者同时到点时，定时生成优先；跑完后监控计时重置，不会在同一时刻重复跑。
	go func() {
		time.Sleep(20 * time.Second)
		firstRun := true
		var lastOffLog time.Time
		for {
			cfg := app.snapshot()
			now := time.Now()

			type cand struct {
				at   time.Time
				kind string
			}
			var cands []cand

			if cfg.Watch.Enabled {
				sec := cfg.Watch.IntervalSec
				if sec < 60 {
					sec = 60
				}
				w := time.Duration(sec) * time.Second
				if firstRun {
					w = 0 // 启动后立刻扫一次
				}
				// 连续失败时指数退避，避免在 115 限流期间越刷越糟
				app.jobMu.Lock()
				fails := app.watchFail
				app.jobMu.Unlock()
				if fails > 0 {
					mult := 1 << fails
					if mult > 16 {
						mult = 16
					}
					w *= time.Duration(mult)
				}
				if w > 0 {
					// ±10% 抖动，避免固定周期的机器特征
					w += time.Duration(float64(w) * 0.1 * (rand.Float64()*2 - 1))
				}
				cands = append(cands, cand{now.Add(w), "watch"})
			}
			if cfg.Schedule.Mode != "off" {
				cands = append(cands, cand{nextScheduledAt(cfg.Schedule), "schedule"})
			}
			if len(cands) == 0 {
				// 两个都关了：每分钟回来看一眼有没有重新打开
				if lastOffLog.IsZero() || time.Since(lastOffLog) > 10*time.Minute {
					reason := "实时监控和定时生成都已关闭"
					if cfg.Schedule.Mode == "off" && cfg.Watch.Enabled {
						reason = "定时生成已关闭"
					}
					app.logf("%s，当前不会自动执行任何同步", reason)
					lastOffLog = time.Now()
				}
				firstRun = false
				time.Sleep(time.Minute)
				continue
			}

			// 定时关了、监控还开着：提示一次（10 分钟最多一条）
			if cfg.Schedule.Mode == "off" && cfg.Watch.Enabled &&
				(lastOffLog.IsZero() || time.Since(lastOffLog) > 10*time.Minute) {
				app.logf("定时生成已关闭，只保留实时监控（每 %d 秒）", cfg.Watch.IntervalSec)
				lastOffLog = time.Now()
			}
			// 选最早触发的；同一时刻定时生成优先
			pick := cands[0]
			for _, c := range cands[1:] {
				if c.at.Before(pick.at) || (c.at.Equal(pick.at) && c.kind == "schedule") {
					pick = c
				}
			}
			firstRun = false

			if d := time.Until(pick.at); d > 0 {
				if pick.kind == "schedule" {
					app.logf("定时生成排队中：%s，下次 %s（约 %.0f 分钟后）",
						describeSchedule(cfg.Schedule), pick.at.Format("01-02 15:04"), d.Minutes())
				}
				time.Sleep(d)
			}
			if pick.kind == "schedule" {
				app.logf("定时生成触发：%s", describeSchedule(cfg.Schedule))
			}

			app.jobMu.Lock()
			busy := app.running
			app.jobMu.Unlock()
			if !busy {
				app.jobMu.Lock()
				app.running = true
				app.jobMu.Unlock()
				stat, err := app.generate()
				app.jobMu.Lock()
				app.running = false
				app.progress = ""
				if err != nil {
					app.lastErr = err.Error()
					app.watchFail++
					if app.watchFail == 1 || app.watchFail%5 == 0 {
						app.logf("扫描失败（连续 %d 次），已自动放慢扫描频率：%v", app.watchFail, err)
					}
				} else {
					app.watchFail = 0
					app.lastStat = stat
					app.lastRun = time.Now()
				}
				app.jobMu.Unlock()
			}
		}
	}()

	addr := fmt.Sprintf("%s:%d", cfg.HTTP.Host, cfg.HTTP.Port)
	srv := &http.Server{
		Addr:              addr,
		Handler:           app.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	app.logf("监听 %s", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
