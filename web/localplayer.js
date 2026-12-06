/* 影视管理平台 — Emby 页面注入脚本
 *
 * 由反代注入到 Emby 网页里，在影片详情页左下角加一排「本地播放器」按钮。
 * 点击 → 向网关查这个条目的 strm 地址 → 用对应播放器协议唤起本机播放器。
 *
 * 协议拼法参考开源项目 bpking1/embyExternalUrl。
 */
(function () {
  'use strict';

  var BAR_ID = 'dsh-lp-bar';
  var TTL = 2500; // 按钮恢复可用时间

  /* ---------- 环境判断 ---------- */
  var ua = navigator.userAgent || '';
  var OS = {
    win: /Windows|compatible/i.test(ua),
    mac: /Macintosh|MacIntel|Mac OS X/i.test(ua),
    ios: /iPad|iPhone|iPod/i.test(ua),
    android: /Android/i.test(ua),
    linux: /Linux/i.test(ua) && !/Android/i.test(ua)
  };

  /* ---------- 播放器定义 ---------- */
  function b64url(s) {
    try {
      return btoa(unescape(encodeURIComponent(s)))
        .replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
    } catch (e) { return ''; }
  }

  var PLAYERS = [
    { id: 'pot', name: 'PotPlayer', on: OS.win,
      make: function (u) { return 'potplayer://' + encodeURI(u); } },

    { id: 'vlc', name: 'VLC', on: OS.win || OS.mac || OS.linux || OS.android,
      make: function (u) {
        if (OS.android) return 'intent:' + encodeURI(u) + '#Intent;package=org.videolan.vlc;end';
        return 'vlc://' + encodeURI(u);
      } },

    { id: 'mpv', name: 'MPV', on: OS.win || OS.mac,
      make: function (u) {
        var b = b64url(u);
        return b ? 'mpv://play/' + b : 'mpv://' + encodeURI(u);
      } },

    { id: 'stellar', name: '恒星播放器', on: OS.win || OS.mac || OS.android,
      make: function (u) { return 'stellar://play/' + encodeURI(u); } },

    { id: 'iina', name: 'IINA', on: OS.mac,
      make: function (u) { return 'iina://weblink?url=' + encodeURIComponent(u) + '&new_window=1'; } },

    { id: 'infuse', name: 'Infuse', on: OS.ios || OS.mac,
      make: function (u) { return 'infuse://x-callback-url/play?url=' + encodeURIComponent(u); } },

    { id: 'nplayer', name: 'nPlayer', on: OS.ios || OS.android || OS.mac,
      make: function (u) {
        if (OS.mac) return 'nplayer-mac://weblink?url=' + encodeURIComponent(u) + '&new_window=1';
        return 'nplayer-' + encodeURI(u);
      } },

    { id: 'mx', name: 'MX Player', on: OS.android,
      make: function (u) {
        return 'intent:' + encodeURI(u) +
          '#Intent;package=com.mxtech.videoplayer.ad;type=video/*;end';
      } },

    { id: 'ddplay', name: '弹弹Play', on: OS.win || OS.android,
      make: function (u) {
        if (OS.android) {
          return 'intent:' + encodeURI(u) +
            '#Intent;package=com.xyoye.dandanplay;type=video/*;end';
        }
        return 'ddplay:' + encodeURI(u);
      } }
  ];

  /* ---------- 取当前影片 id / 令牌 ---------- */
  function itemId() {
    var h = location.hash || '';
    var m = /[?&]id=([0-9a-zA-Z]+)/.exec(h);
    if (m) return m[1];
    m = /#!?\/item\/([0-9a-zA-Z]+)/.exec(h);
    if (m) return m[1];
    m = /^#\/item\?id=([0-9a-zA-Z]+)/.exec(h);
    return m ? m[1] : '';
  }

  function token() {
    try {
      if (window.ApiClient && window.ApiClient.accessToken) return window.ApiClient.accessToken();
    } catch (e) {}
    try {
      var t = localStorage.getItem('accessToken');
      if (t) return t.replace(/^"|"$/g, '');
    } catch (e) {}
    var m = /[?&]api_key=([0-9a-zA-Z]+)/.exec(location.href);
    return m ? m[1] : '';
  }

  /* ---------- 界面 ---------- */
  function removeBar() {
    var b = document.getElementById(BAR_ID);
    if (b) b.remove();
  }

  function resolveUrl(id) {
    return fetch('/media/resolve?id=' + encodeURIComponent(id) +
                 '&token=' + encodeURIComponent(token()))
      .then(function (r) { return r.json(); })
      .then(function (d) {
        if (!d || !d.ok || !d.url) throw new Error((d && d.error) || '未找到播放地址');
        return d.url;
      });
  }

  function launch(url) {
    var a = document.createElement('a');
    a.href = url;
    a.style.display = 'none';
    document.body.appendChild(a);
    a.click();
    setTimeout(function () { a.remove(); }, 1000);
  }

  function buildBar() {
    var box = document.createElement('div');
    box.id = BAR_ID;
    box.style.cssText = [
      'position:fixed', 'left:20px', 'bottom:20px', 'z-index:99999',
      'display:flex', 'flex-wrap:wrap', 'align-items:center', 'gap:6px',
      'max-width:min(560px,90vw)', 'padding:8px 10px',
      'background:rgba(20,24,32,.94)', 'border:1px solid rgba(255,255,255,.12)',
      'border-radius:10px', 'box-shadow:0 6px 20px rgba(0,0,0,.45)',
      'font:13px/1.4 system-ui,-apple-system,"Microsoft YaHei",sans-serif'
    ].join(';');

    var tip = document.createElement('span');
    tip.textContent = '本地播放器';
    tip.style.cssText = 'color:#8a93a5;margin-right:4px;white-space:nowrap';
    box.appendChild(tip);

    var list = PLAYERS.filter(function (p) { return p.on; });
    var cacheUrl = null, cacheAt = 0;

    list.forEach(function (p) {
      var btn = document.createElement('button');
      btn.type = 'button';
      btn.textContent = p.name;
      btn.style.cssText = [
        'padding:6px 11px', 'border-radius:7px', 'border:0', 'cursor:pointer',
        'background:#00a4dc', 'color:#fff', 'font-size:12.5px', 'white-space:nowrap'
      ].join(';');
      btn.onclick = function () {
        var id = itemId();
        if (!id) { alert('没有识别到当前片子'); return; }
        btn.disabled = true;
        var old = btn.textContent;
        btn.textContent = '查询中…';
        var get = (cacheUrl && Date.now() - cacheAt < 60000)
          ? Promise.resolve(cacheUrl)
          : resolveUrl(id).then(function (u) { cacheUrl = u; cacheAt = Date.now(); return u; });
        get.then(function (u) {
          launch(p.make(u));
          btn.textContent = '已发送';
        }).catch(function (e) {
          alert('打开失败：' + e.message);
        }).then(function () {
          setTimeout(function () { btn.disabled = false; btn.textContent = old; }, TTL);
        });
      };
      box.appendChild(btn);
    });

    // 复制地址
    var cp = document.createElement('button');
    cp.type = 'button';
    cp.textContent = '复制地址';
    cp.style.cssText = [
      'padding:6px 11px', 'border-radius:7px', 'cursor:pointer',
      'background:transparent', 'color:#aab3c5', 'font-size:12.5px',
      'border:1px solid rgba(255,255,255,.18)', 'white-space:nowrap'
    ].join(';');
    cp.onclick = function () {
      var id = itemId();
      if (!id) return;
      resolveUrl(id).then(function (u) {
        navigator.clipboard && navigator.clipboard.writeText(u);
        cp.textContent = '已复制';
        setTimeout(function () { cp.textContent = '复制地址'; }, TTL);
      }).catch(function (e) { alert('获取地址失败：' + e.message); });
    };
    box.appendChild(cp);

    return box;
  }

  function tick() {
    var id = itemId();
    if (!id) { removeBar(); return; }
    if (!document.getElementById(BAR_ID)) {
      if (document.body) document.body.appendChild(buildBar());
    }
  }

  window.addEventListener('hashchange', function () { setTimeout(tick, 400); });
  setInterval(tick, 1200);
  if (document.readyState !== 'loading') setTimeout(tick, 800);
  else document.addEventListener('DOMContentLoaded', function () { setTimeout(tick, 800); });
})();
