package main

import (
	"errors"
	"fmt"
	"log"
	"math/rand"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

func main() {
	// 限定 Go 堆目标，避免封面生成时堆膨胀（峰值约 45MB）
	debug.SetMemoryLimit(48 << 20)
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
	app := &App{cfgPath: cfgPath, cfg: cfg, startAt: time.Now(), schedWake: make(chan struct{}, 1)}
	app.limiter = newPlayLimiter()
	// 登录会话（内存态）与失败封禁（落盘 bans.json，重启不清零）
	app.sess = newSessionStore()
	app.bans = newBanStore(filepath.Dir(cfgPath))
	authStop := make(chan struct{})
	app.bans.startFlusher(authStop)
	app.sess.startSweeper(authStop)
	app.loadIndex()
	app.loadPathIndex()
	app.loadDirIndex(cfg)
	app.loadOwners()
	app.loadDevices()
	app.sys = NewSysSampler()
	app.sys.Start()
	watchState := "关"
	if cfg.Watch.Enabled {
		watchState = "开"
	}
	app.logf("[SVC] 影视管理平台启动｜版本 %s｜Go %s｜配置 %s｜网盘路径 %s｜保存目录 %s｜播放模式 %s｜实时监控 %s",
		appVersion, runtime.Version(), cfgPath, nonEmpty(cfg.Strm.RootName, "/"), cfg.Strm.OutDir,
		cfg.Strm.PlayMode, watchState)
	app.applyEmbyProxy()
	go app.coverLoop(make(chan struct{}))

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
		// offNotice 记住上一次已经提示过的「同步关闭」状态。
		// 状态没变就不重复写日志：原来按 10 分钟节流，会导致每天 144 条同样的废话，
		// 把内存里 500 条的日志缓冲挤满，真事件反而看不见。
		// 只有「状态变化」或「重新开启后再关闭」时才再提示一次。
		offNotice := ""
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
				// 两个都关了：每分钟回来看一眼有没有重新打开。
				// 这里只会提示一次，之后状态不变就不再刷日志。
				app.noticeOnce(&offNotice, "实时监控和定时生成都已关闭，当前不会自动执行任何同步")
				firstRun = false
				select {
				case <-time.After(time.Minute):
				case <-app.schedWake:
				}
				continue
			}

			// 定时关了、监控还开着：同样只提示一次
			if cfg.Schedule.Mode == "off" && cfg.Watch.Enabled {
				app.noticeOnce(&offNotice, fmt.Sprintf(
					"定时生成已关闭，只保留实时监控（每 %d 秒）", cfg.Watch.IntervalSec))
			} else {
				// 两边都在跑，清空记录，下次再关闭时重新提示一次
				offNotice = ""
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
					app.logf("[GEN] 定时生成排队中：%s，下次 %s（约 %.0f 分钟后）",
						describeSchedule(cfg.Schedule), pick.at.Format("01-02 15:04"), d.Minutes())
				}
				select {
				case <-time.After(d):
				case <-app.schedWake:
					// 配置改了：立刻回到循环开头重新计算
					continue
				}
			}
			if pick.kind == "schedule" {
				app.logf("[GEN] 定时生成触发：%s", describeSchedule(cfg.Schedule))
			}

			app.jobMu.Lock()
			busy := app.running
			app.jobMu.Unlock()
			if !busy {
				app.jobMu.Lock()
				app.running = true
				app.jobMu.Unlock()
				var stat GenStat
				var err error
				if pick.kind == "watch" {
					// 实时监控 → 拉一次「最近操作」，只处理增删（1 次调用）
					stat, err = app.incrementalSync(cfg)
					if err != nil {
						app.jobMu.Lock()
						app.watchFail++
						fails := app.watchFail
						app.jobMu.Unlock()
						if fails >= 3 {
							app.logf("[WATCH] 增量连续失败 %d 次，改为执行一次全量目录树", fails)
							stat, err = app.runGenerate(time.Now())
							if err == nil {
								app.watchFail = 0
							}
						}
					}
				} else {
					stat, err = app.runGenerate(time.Now())
				}
				app.jobMu.Lock()
				app.running = false
				app.progress = ""
				app.progressPct = 0
				if err != nil {
					app.lastErr = err.Error()
					app.watchFail++
					if app.watchFail == 1 || app.watchFail%5 == 0 {
						app.logf("[WARN] 同步失败（连续 %d 次），已自动放慢频率：%v", app.watchFail, err)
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
	app.logf("[SVC] 监听 %s", addr)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatal(err)
	}
}
