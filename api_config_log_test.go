package main

import (
	"strings"
	"testing"
)

func TestCollectChangesReportsStrmInputs(t *testing.T) {
	old := &Config{}
	old.Strm.PublicBase = "http://old:9527"
	old.Strm.OutDir = "/old/strm"
	old.Strm.RootName = "/Old"
	old.Strm.RootCID = "111"
	old.Auth.Token = "old-secret-token"
	old.Auth.SignKey = "old-secret-key"

	next := *old
	next.Strm.PublicBase = "http://new:9537"
	next.Strm.OutDir = "/new/strm"
	next.Strm.RootName = "/New"
	next.Strm.RootCID = "222"
	next.Auth.Token = "new-secret-token"
	next.Auth.NoToken = true
	next.Auth.SignStrm = true
	next.Auth.SignKey = "new-secret-key"

	app := &App{}
	lines := app.collectChanges(&next, old.Schedule, "", old.Watch.Enabled, old.Watch.IntervalSec,
		old.Strm.Prune, nil, nil,
		old.Strm.PublicBase, old.Strm.OutDir, old.Strm.RootName, old.Strm.RootCID,
		old.Auth.Token, old.Auth.NoToken, old.Auth.SignStrm, old.Auth.SignKey)
	got := strings.Join(lines, "\n")

	for _, want := range []string{
		"对外地址",
		"保存目录",
		"监控路径",
		"播放 token 已更新",
		"免 token 播放：关 → 开",
		"播放签名校验：关 → 开",
		"播放签名密钥已更新",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("缺少配置变更日志 %q\n实际：\n%s", want, got)
		}
	}
	for _, secret := range []string{"new-secret-token", "new-secret-key", "old-secret-token", "old-secret-key"} {
		if strings.Contains(got, secret) {
			t.Errorf("日志泄露了敏感值 %q：\n%s", secret, got)
		}
	}
}
