package com.vaultd.app;

import android.app.Activity;
import android.content.Intent;
import android.graphics.Typeface;
import android.net.Uri;
import android.os.Bundle;
import android.os.Handler;
import android.os.Looper;
import android.text.TextUtils;
import android.util.Base64;
import android.util.TypedValue;
import android.view.Gravity;
import android.view.View;
import android.view.ViewGroup;
import android.webkit.CookieManager;
import android.webkit.ValueCallback;
import android.webkit.WebChromeClient;
import android.webkit.WebSettings;
import android.webkit.WebView;
import android.webkit.WebViewClient;
import android.widget.Button;
import android.widget.LinearLayout;
import android.widget.TextView;

import java.nio.charset.StandardCharsets;

/**
 * 应用内打开中国移动云盘网页版（yun.139.com/w/），用户用手机号登录后，
 * 从 WebView 的 cookie 里自动抓取 139 的 authorization 授权串并回传给设置页。
 *
 * 以前用户得自己在电脑浏览器按 F12、从请求头里复制 Basic 后的 Base64 再贴回来；
 * 这里把「登录网页版 → 抓 authorization → 校验格式 → 自动填入并连接」串成一步。
 * 只做 cookie 读取与格式校验，登录本身完全走官方网页，不碰账号密码。
 */
public class Login139Activity extends Activity {
    public static final String EXTRA_AUTH = "authorization";

    private static final String HOME = "https://yun.139.com/w/";
    private static final long POLL_MS = 600;
    private static final long GIVE_UP_MS = 10 * 60 * 1000; // 登录页最多等 10 分钟

    private WebView web;
    private final Handler handler = new Handler(Looper.getMainLooper());
    private boolean done;
    private long startedAt;
    private boolean dark;

    private final Runnable poll = new Runnable() {
        @Override
        public void run() {
            if (done) return;
            if (System.currentTimeMillis() - startedAt > GIVE_UP_MS) {
                finish();
                return;
            }
            String auth = captureFromCookies();
            if (auth != null) {
                finishWithAuth(auth);
                return;
            }
            // CookieManager 一般能读到 HttpOnly 的 authorization；万一读不到，再从页面 document.cookie 兜底捞一次。
            if (web != null) {
                try {
                    web.evaluateJavascript("(function(){try{return document.cookie||''}catch(e){return ''}})()",
                            new ValueCallback<String>() {
                                @Override
                                public void onReceiveValue(String value) {
                                    String a = validAuth(unquote(value));
                                    if (a != null) finishWithAuth(a);
                                }
                            });
                } catch (Throwable ignore) {
                }
            }
            handler.postDelayed(this, POLL_MS);
        }
    };

    @Override
    protected void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);
        startedAt = System.currentTimeMillis();
        dark = isDark();
        int bg = dark ? 0xFF0F1419 : 0xFFF2F5F8;
        int fg = dark ? 0xFFE8EEF4 : 0xFF1B2430;
        int sub = dark ? 0xFF8FA3B5 : 0xFF5B6B7C;
        getWindow().setBackgroundDrawable(new android.graphics.drawable.ColorDrawable(bg));

        LinearLayout root = new LinearLayout(this);
        root.setOrientation(LinearLayout.VERTICAL);
        root.setBackgroundColor(bg);

        // 顶栏：标题 + 清除登录态 + 关闭
        LinearLayout bar = new LinearLayout(this);
        bar.setOrientation(LinearLayout.HORIZONTAL);
        bar.setGravity(Gravity.CENTER_VERTICAL);
        bar.setPadding(dp(16), dp(10), dp(8), dp(10));
        TextView title = new TextView(this);
        title.setText("登录中国移动云盘");
        title.setTextColor(fg);
        title.setTextSize(TypedValue.COMPLEX_UNIT_SP, 17);
        title.setTypeface(Typeface.DEFAULT_BOLD);
        bar.addView(title, new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));
        Button reset = new Button(this);
        reset.setText("清登录态");
        reset.setAllCaps(false);
        reset.setTextSize(TypedValue.COMPLEX_UNIT_SP, 13);
        reset.setOnClickListener(new View.OnClickListener() {
            @Override
            public void onClick(View v) {
                clearYunCookies();
                if (web != null) web.loadUrl(HOME);
            }
        });
        bar.addView(reset);
        Button close = new Button(this);
        close.setText("关闭");
        close.setAllCaps(false);
        close.setTextSize(TypedValue.COMPLEX_UNIT_SP, 13);
        close.setOnClickListener(new View.OnClickListener() {
            @Override
            public void onClick(View v) {
                finish();
            }
        });
        bar.addView(close);
        root.addView(bar);

        TextView hint = new TextView(this);
        hint.setText("在下面用手机号登录网页版；登录成功后会自动带回授权串并连接云端。");
        hint.setTextColor(sub);
        hint.setTextSize(TypedValue.COMPLEX_UNIT_SP, 12);
        hint.setPadding(dp(16), 0, dp(16), dp(8));
        root.addView(hint);

        web = new WebView(this);
        WebSettings s = web.getSettings();
        s.setJavaScriptEnabled(true);
        s.setDomStorageEnabled(true);
        s.setDatabaseEnabled(true);
        s.setAllowFileAccess(false);
        s.setAllowContentAccess(false);
        s.setSupportMultipleWindows(false);
        // 网页版对 Android WebView 的 "wv" 标记有时会区别对待，去掉它当普通手机浏览器用
        try {
            String ua = s.getUserAgentString();
            if (ua != null) {
                ua = ua.replace("; wv", "").replace("Version/4.0 ", "");
                s.setUserAgentString(ua);
            }
        } catch (Throwable ignore) {
        }
        CookieManager cm = CookieManager.getInstance();
        cm.setAcceptCookie(true);
        cm.setAcceptThirdPartyCookies(web, true);
        web.setBackgroundColor(bg);
        web.setWebChromeClient(new WebChromeClient());
        web.setWebViewClient(new WebViewClient() {
            @Override
            public boolean shouldOverrideUrlLoading(WebView view, String url) {
                return false;
            }
        });
        root.addView(web, new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, 0, 1f));

        setContentView(root);
        web.loadUrl(HOME);
        handler.postDelayed(poll, 800);
    }

    // ---------- 抓取与校验 ----------

    /** 先看 WebView 里已经有没有可用的授权串（同设备上次登录留下的）。 */
    private String captureFromCookies() {
        try {
            CookieManager cm = CookieManager.getInstance();
            String[] urls = {HOME, "https://yun.139.com/", "https://.139.com/"};
            for (String u : urls) {
                String a = findAuthorization(cm.getCookie(u));
                if (a != null) return a;
            }
        } catch (Throwable ignore) {
        }
        return null;
    }

    static String findAuthorization(String cookieHeader) {
        if (cookieHeader == null || cookieHeader.isEmpty()) return null;
        String[] parts = cookieHeader.split(";");
        for (String p : parts) {
            String kv = p.trim();
            int eq = kv.indexOf('=');
            if (eq <= 0) continue;
            String name = kv.substring(0, eq).trim();
            if (!"authorization".equals(name)) continue;
            String a = validAuth(kv.substring(eq + 1));
            if (a != null) return a;
        }
        return null;
    }

    private static String unquote(String jsValue) {
        if (jsValue == null) return "";
        String s = jsValue.trim();
        // evaluateJavascript 返回的是 JSON 字符串字面量（带引号和转义）
        if (s.length() >= 2 && s.startsWith("\"") && s.endsWith("\"")) {
            s = s.substring(1, s.length() - 1).replace("\\\"", "\"").replace("\\\\", "\\");
        }
        return s;
    }

    /**
     * 把 cookie 里的 authorization 值整理成 vaultd 能直接用的授权串：
     * 去掉可能带上的 "Basic " 前缀、首尾引号、URL 编码与空白；再按服务端 splitAuth 的规则本地校验
     * （Base64 → "pc:账号:seg0|seg1|seg2|过期毫秒|token"，过期时间必须还在未来）。
     * 不合格的（旧 cookie、半截值）返回 null，继续等登录完成。
     */
    static String validAuth(String raw) {
        if (raw == null) return null;
        String s = raw.trim();
        if (s.length() >= 2 && s.startsWith("\"") && s.endsWith("\"")) {
            s = s.substring(1, s.length() - 1).trim();
        }
        try {
            s = Uri.decode(s);
        } catch (Throwable ignore) {
        }
        if (s.regionMatches(true, 0, "Basic ", 0, 6)) s = s.substring(6).trim();
        s = s.replaceAll("\\s+", "");
        if (s.length() < 40) return null;
        for (int i = 0; i < s.length(); i++) {
            char c = s.charAt(i);
            boolean ok = (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
                    || c == '+' || c == '/' || c == '=';
            if (!ok) return null;
        }
        try {
            String padded = s;
            int mod = padded.length() % 4;
            if (mod > 0) padded = padded + "====".substring(0, 4 - mod);
            byte[] dec = Base64.decode(padded, Base64.DEFAULT);
            String text = new String(dec, StandardCharsets.UTF_8);
            String[] segs = text.split(":", 3);
            if (segs.length < 3 || segs[1].isEmpty()) return null;
            String[] tok = segs[2].split("\\|");
            if (tok.length < 4) return null;
            long expireMs = Long.parseLong(tok[3]);
            if (expireMs <= System.currentTimeMillis() + 60_000L) return null; // 已过期（或快过期）的旧串不要
            return s;
        } catch (Exception e) {
            return null;
        }
    }

    /** 退出登录 / 换账号：把 139 域下的 cookie 全部置为过期，再重新打开登录页。 */
    private void clearYunCookies() {
        CookieManager cm = CookieManager.getInstance();
        for (String u : new String[]{HOME, "https://yun.139.com/"}) {
            String all = null;
            try {
                all = cm.getCookie(u);
            } catch (Throwable ignore) {
            }
            if (TextUtils.isEmpty(all)) continue;
            for (String p : all.split(";")) {
                int eq = p.indexOf('=');
                if (eq <= 0) continue;
                String name = p.substring(0, eq).trim();
                if (name.isEmpty()) continue;
                // 同名 cookie 可能挂在 yun.139.com（host-only）或 .139.com（域）上，两边都清掉
                try {
                    cm.setCookie("https://yun.139.com/", name + "=; Max-Age=0; Path=/");
                } catch (Throwable ignore) {
                }
                try {
                    cm.setCookie("https://yun.139.com/", name + "=; Max-Age=0; Path=/; Domain=.139.com");
                } catch (Throwable ignore) {
                }
            }
        }
        try {
            cm.flush();
        } catch (Throwable ignore) {
        }
    }

    private void finishWithAuth(String auth) {
        if (done || auth == null) return;
        done = true;
        handler.removeCallbacksAndMessages(null);
        Intent data = new Intent();
        data.putExtra(EXTRA_AUTH, auth);
        setResult(RESULT_OK, data);
        finish();
    }

    private boolean isDark() {
        String t = SyncPrefs.theme(this);
        if ("dark".equals(t)) return true;
        if ("light".equals(t)) return false;
        int mode = getResources().getConfiguration().uiMode & android.content.res.Configuration.UI_MODE_NIGHT_MASK;
        return mode != android.content.res.Configuration.UI_MODE_NIGHT_NO;
    }

    private int dp(int v) {
        return Math.round(v * getResources().getDisplayMetrics().density);
    }

    @Override
    public void onBackPressed() {
        finish();
    }

    @Override
    protected void onDestroy() {
        done = true;
        handler.removeCallbacksAndMessages(null);
        try {
            CookieManager.getInstance().flush();
        } catch (Throwable ignore) {
        }
        if (web != null) {
            try {
                ViewGroup parent = (ViewGroup) web.getParent();
                if (parent != null) parent.removeView(web);
                web.destroy();
            } catch (Throwable ignore) {
            }
            web = null;
        }
        super.onDestroy();
    }
}
