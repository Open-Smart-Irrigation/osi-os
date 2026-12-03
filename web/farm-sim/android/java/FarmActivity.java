package org.opensmartirrigation.farmsim;

import android.app.Activity;
import android.content.ActivityNotFoundException;
import android.content.Intent;
import android.net.Uri;
import android.os.Build;
import android.os.Bundle;
import android.view.View;
import android.view.WindowInsets;
import android.view.WindowInsetsController;
import android.webkit.*;
import android.widget.Toast;
import java.io.ByteArrayInputStream;
import java.io.IOException;
import java.io.OutputStream;
import java.nio.charset.StandardCharsets;
import java.util.Collections;

public final class FarmActivity extends Activity {
    private static final String HOST = "appassets.androidplatform.net";
    private static final String PATH = "/game/";
    private static final String HOME = "https://" + HOST + PATH + "index.html?android&lang=en";
    private static final int OPEN = 1, SAVE = 2;
    private WebView web;
    private ValueCallback<Uri[]> selectedFile;
    private String pendingSave;

    @Override public void onCreate(Bundle state) {
        super.onCreate(state);
        if ((getApplicationInfo().flags & android.content.pm.ApplicationInfo.FLAG_DEBUGGABLE) != 0) {
            WebView.setWebContentsDebuggingEnabled(true);
        }
        web = new WebView(this);
        web.setBackgroundColor(0xff183c36);
        web.setOverScrollMode(View.OVER_SCROLL_NEVER);
        WebSettings settings = web.getSettings();
        settings.setJavaScriptEnabled(true);
        settings.setDomStorageEnabled(true);
        settings.setAllowFileAccess(false);
        settings.setAllowContentAccess(false);
        settings.setMixedContentMode(WebSettings.MIXED_CONTENT_NEVER_ALLOW);
        settings.setSupportZoom(false);
        web.setWebViewClient(new WebViewClient() {
            @Override public boolean shouldOverrideUrlLoading(WebView view, WebResourceRequest request) {
                return !isPackaged(request.getUrl());
            }
            @Override public WebResourceResponse shouldInterceptRequest(WebView view, WebResourceRequest request) {
                Uri url = request.getUrl();
                if (isPackaged(url) && "GET".equals(request.getMethod())) {
                    String asset = url.getPath().substring(PATH.length());
                    if (asset.matches("[A-Za-z0-9_./-]+") && !asset.contains("..")) {
                        try {
                            return new WebResourceResponse(mime(asset), "UTF-8", 200, "OK",
                                Collections.singletonMap("X-Content-Type-Options", "nosniff"),
                                getAssets().open("site/" + asset));
                        } catch (IOException missing) {
                            return notFound();
                        }
                    }
                }
                return notFound();
            }
        });
        web.setWebChromeClient(new WebChromeClient() {
            @Override public boolean onShowFileChooser(WebView view, ValueCallback<Uri[]> callback, FileChooserParams params) {
                if (selectedFile != null) selectedFile.onReceiveValue(null);
                selectedFile = callback;
                Intent picker = new Intent(Intent.ACTION_OPEN_DOCUMENT)
                    .addCategory(Intent.CATEGORY_OPENABLE).setType("application/json");
                try {
                    startActivityForResult(picker, OPEN);
                } catch (ActivityNotFoundException error) {
                    selectedFile = null;
                    callback.onReceiveValue(null);
                    notice("No app can open replay files.");
                }
                return true;
            }
        });
        web.addJavascriptInterface(new FarmFiles(), "FarmFiles");
        setContentView(web);
        immersive();
        web.loadUrl(HOME);
    }

    private static boolean isPackaged(Uri url) {
        return "https".equals(url.getScheme()) && HOST.equals(url.getHost()) &&
            url.getPort() == -1 && url.getPath() != null && url.getPath().startsWith(PATH);
    }

    private static WebResourceResponse notFound() {
        return new WebResourceResponse("text/plain", "UTF-8", 404, "Not Found",
            Collections.emptyMap(), new ByteArrayInputStream(new byte[0]));
    }

    private static String mime(String asset) {
        if (asset.endsWith(".js")) return "text/javascript";
        if (asset.endsWith(".css")) return "text/css";
        if (asset.endsWith(".html")) return "text/html";
        if (asset.endsWith(".json")) return "application/json";
        if (asset.endsWith(".png")) return "image/png";
        if (asset.endsWith(".woff2")) return "font/woff2";
        return "application/octet-stream";
    }

    private final class FarmFiles {
        @JavascriptInterface public void save(String name, String value) {
            boolean replay = "farm-replay.json".equals(name);
            if ((!replay && !"farm-log.jsonl".equals(name)) || value == null || value.length() > 24_000_000) return;
            runOnUiThread(() -> {
                String current = web.getUrl();
                if (pendingSave != null || current == null || !isPackaged(Uri.parse(current))) return;
                pendingSave = value;
                Intent picker = new Intent(Intent.ACTION_CREATE_DOCUMENT)
                    .addCategory(Intent.CATEGORY_OPENABLE)
                    .setType(replay ? "application/json" : "application/octet-stream")
                    .putExtra(Intent.EXTRA_TITLE, name);
                try {
                    startActivityForResult(picker, SAVE);
                } catch (ActivityNotFoundException error) {
                    pendingSave = null;
                    notice("No app can save this file.");
                }
            });
        }
    }

    @Override protected void onActivityResult(int request, int result, Intent data) {
        super.onActivityResult(request, result, data);
        Uri file = result == RESULT_OK && data != null ? data.getData() : null;
        if (request == OPEN && selectedFile != null) {
            ValueCallback<Uri[]> callback = selectedFile;
            selectedFile = null;
            callback.onReceiveValue(file == null ? null : new Uri[]{file});
        } else if (request == SAVE) {
            String value = pendingSave;
            pendingSave = null;
            if (file == null || value == null) return;
            new Thread(() -> {
                try (OutputStream stream = getContentResolver().openOutputStream(file)) {
                    if (stream == null) throw new IOException("Document unavailable");
                    stream.write(value.getBytes(StandardCharsets.UTF_8));
                    runOnUiThread(() -> notice("File saved."));
                } catch (IOException | SecurityException error) {
                    runOnUiThread(() -> notice("Could not save the file."));
                }
            }, "farm-save").start();
        }
    }

    private void notice(String text) { Toast.makeText(this, text, Toast.LENGTH_SHORT).show(); }

    private void immersive() {
        if (Build.VERSION.SDK_INT >= 30) {
            WindowInsetsController controller = getWindow().getInsetsController();
            if (controller != null) {
                controller.setSystemBarsBehavior(WindowInsetsController.BEHAVIOR_SHOW_TRANSIENT_BARS_BY_SWIPE);
                controller.hide(WindowInsets.Type.systemBars());
            }
        } else {
            getWindow().getDecorView().setSystemUiVisibility(
                View.SYSTEM_UI_FLAG_FULLSCREEN | View.SYSTEM_UI_FLAG_HIDE_NAVIGATION |
                View.SYSTEM_UI_FLAG_IMMERSIVE_STICKY);
        }
    }

    @Override public void onWindowFocusChanged(boolean focused) {
        super.onWindowFocusChanged(focused);
        if (focused) immersive();
    }
    @Override protected void onPause() { web.onPause(); super.onPause(); }
    @Override protected void onResume() { super.onResume(); web.onResume(); immersive(); }
    @Override public void onBackPressed() {
        web.evaluateJavascript("!window.dispatchEvent(new Event('farmback',{cancelable:true}))",
            handled -> { if (!"true".equals(handled)) finish(); });
    }
}
