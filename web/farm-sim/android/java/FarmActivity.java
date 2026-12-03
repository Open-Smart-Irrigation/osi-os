package org.opensmartirrigation.farmsim;

import android.app.Activity;
import android.content.ActivityNotFoundException;
import android.content.Intent;
import android.net.Uri;
import android.os.Build;
import android.os.Bundle;
import android.util.AtomicFile;
import android.view.View;
import android.view.WindowInsets;
import android.view.WindowInsetsController;
import android.webkit.*;
import android.widget.Toast;
import java.io.ByteArrayInputStream;
import java.io.File;
import java.io.FileNotFoundException;
import java.io.FileOutputStream;
import java.io.IOException;
import java.io.OutputStream;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.Arrays;
import java.util.Collections;

public final class FarmActivity extends Activity {
    private static final String HOST = "appassets.androidplatform.net";
    private static final String PATH = "/game/";
    private static final String HOME = "https://" + HOST + PATH + "index.html?android&lang=en";
    private static final int OPEN = 1, SAVE = 2;
    private static final int MAX_SAVE_BYTES = 24_000_000;
    private static final Object PLACE_LOCK = new Object();
    private static boolean exportInProgress;
    private WebView web;
    private ValueCallback<Uri[]> selectedFile;
    private File pendingSave;

    @Override public void onCreate(Bundle state) {
        super.onCreate(state);
        String pending = state == null ? null : state.getString("pendingExport");
        if (pending != null && pending.matches("farm-export-[0-9]+[.]tmp")) {
            pendingSave = new File(getCacheDir(), pending);
        }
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
                if (selectedFile != null || pendingSave != null || exportInProgress) {
                    callback.onReceiveValue(null);
                    notice("Finish the open file picker first.");
                    return true;
                }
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

    private AtomicFile place(String key) {
        if (key == null || !key.matches("osi-farm[.]place[.](m1-dev|[A-Za-z0-9_-]{1,96}[.]js)([.]blue-crate)?")) {
            throw new IllegalArgumentException("Invalid save slot");
        }
        return new AtomicFile(new File(getFilesDir(), key));
    }

    private final class FarmFiles {
        @JavascriptInterface public void finishFarm() { runOnUiThread(FarmActivity.this::finish); }

        @JavascriptInterface public String loadPlace(String key) {
            synchronized (PLACE_LOCK) {
                AtomicFile slot = place(key);
                try {
                    return new String(slot.readFully(), StandardCharsets.UTF_8);
                } catch (IOException failure) {
                    if (failure instanceof FileNotFoundException && Files.notExists(slot.getBaseFile().toPath())) {
                        return null;
                    }
                    throw new IllegalStateException("Could not read the farm save", failure);
                }
            }
        }

        @JavascriptInterface public boolean keepPlace(String key, String value) {
            if (value == null || value.length() > MAX_SAVE_BYTES) return false;
            byte[] bytes = value.getBytes(StandardCharsets.UTF_8);
            if (bytes.length > MAX_SAVE_BYTES) return false;
            synchronized (PLACE_LOCK) {
                AtomicFile slot = place(key);
                FileOutputStream stream = null;
                try {
                    stream = slot.startWrite();
                    stream.write(bytes);
                    stream.getFD().sync();
                    slot.finishWrite(stream);
                    stream = null;
                    return Arrays.equals(bytes, slot.readFully());
                } catch (IOException failure) {
                    if (stream != null) slot.failWrite(stream);
                    return false;
                }
            }
        }

        @JavascriptInterface public void save(String name, String value) {
            boolean replay = "farm-replay.json".equals(name);
            if (!replay && !"farm-log.jsonl".equals(name)) return;
            if (value == null || value.length() > MAX_SAVE_BYTES) {
                runOnUiThread(() -> notice("This file is too large to export."));
                return;
            }
            runOnUiThread(() -> {
                String current = web.getUrl();
                if (current == null || !isPackaged(Uri.parse(current))) return;
                if (pendingSave != null || selectedFile != null || exportInProgress) {
                    notice("Finish the open file picker first.");
                    return;
                }
                try {
                    byte[] bytes = value.getBytes(StandardCharsets.UTF_8);
                    if (bytes.length > MAX_SAVE_BYTES) {
                        notice("This file is too large to export.");
                        return;
                    }
                    pendingSave = File.createTempFile("farm-export-", ".tmp", getCacheDir());
                    try (FileOutputStream stream = new FileOutputStream(pendingSave)) {
                        stream.write(bytes);
                        stream.getFD().sync();
                    }
                    Intent picker = new Intent(Intent.ACTION_CREATE_DOCUMENT)
                        .addCategory(Intent.CATEGORY_OPENABLE)
                        .setType(replay ? "application/json" : "application/octet-stream")
                        .putExtra(Intent.EXTRA_TITLE, name);
                    startActivityForResult(picker, SAVE);
                } catch (ActivityNotFoundException | IOException failure) {
                    discardPendingSave();
                    notice("Could not open a picker for this export.");
                }
            });
        }
    }

    private void discardPendingSave() {
        if (pendingSave != null) pendingSave.delete();
        pendingSave = null;
    }

    @Override protected void onSaveInstanceState(Bundle state) {
        super.onSaveInstanceState(state);
        if (pendingSave != null) state.putString("pendingExport", pendingSave.getName());
    }

    @Override protected void onActivityResult(int request, int result, Intent data) {
        super.onActivityResult(request, result, data);
        Uri file = result == RESULT_OK && data != null ? data.getData() : null;
        if (request == OPEN) {
            ValueCallback<Uri[]> callback = selectedFile;
            selectedFile = null;
            if (callback != null) callback.onReceiveValue(file == null ? null : new Uri[]{file});
            else if (file != null) notice("Farm Sim restarted. Choose Load replay again.");
        } else if (request == SAVE) {
            if (file == null) {
                discardPendingSave();
                return;
            }
            File payload = pendingSave;
            pendingSave = null;
            if (payload == null || !payload.isFile()) {
                notice("Export interrupted. Save the replay again.");
                return;
            }
            exportInProgress = true;
            new Thread(() -> {
                boolean written = false;
                try {
                    try (OutputStream stream = getContentResolver().openOutputStream(file, "wt")) {
                        if (stream == null) throw new IOException("Document unavailable");
                        Files.copy(payload.toPath(), stream);
                    }
                    written = true;
                } catch (IOException | RuntimeException error) {
                    android.util.Log.w("FarmSim", "Replay export failed", error);
                } finally {
                    payload.delete();
                    boolean saved = written;
                    runOnUiThread(() -> {
                        exportInProgress = false;
                        notice(saved ? "File saved." : "Could not save the file.");
                    });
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
