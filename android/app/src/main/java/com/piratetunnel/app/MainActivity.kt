package com.piratetunnel.app

import android.Manifest
import android.annotation.SuppressLint
import android.app.Activity
import android.app.AlertDialog
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Intent
import android.content.pm.PackageManager
import android.graphics.Color
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.os.Handler
import android.os.Looper
import android.os.PowerManager
import android.provider.Settings
import android.view.Gravity
import android.view.View
import android.view.ViewGroup.LayoutParams.MATCH_PARENT
import android.view.ViewGroup.LayoutParams.WRAP_CONTENT
import android.webkit.WebResourceRequest
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.Button
import android.widget.LinearLayout
import android.widget.Switch
import android.widget.TextView
import android.widget.Toast
import kotlin.concurrent.thread

/** Control screen: start/stop, root mode, and the panel itself in a WebView. */
class MainActivity : Activity() {

    private lateinit var status: TextView
    private lateinit var toggle: Button
    private lateinit var rootSwitch: Switch
    private lateinit var web: WebView
    private lateinit var placeholder: TextView
    private val ui = Handler(Looper.getMainLooper())
    private var loaded = false
    private var up = false
    private var system = false
    private var panelVersion = ""

    @SuppressLint("SetJavaScriptEnabled")
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        val bg = Color.parseColor("#070B10")
        val dp = resources.displayMetrics.density

        val bar = LinearLayout(this).apply {
            orientation = LinearLayout.HORIZONTAL
            gravity = Gravity.CENTER_VERTICAL
            setBackgroundColor(Color.parseColor("#0D141C"))
            setPadding((12 * dp).toInt(), (8 * dp).toInt(), (8 * dp).toInt(), (8 * dp).toInt())
        }
        status = TextView(this).apply { setTextColor(Color.WHITE); textSize = 14f }
        rootSwitch = Switch(this).apply {
            text = "Root"
            setTextColor(Color.WHITE)
            isChecked = Panel.useRoot(this@MainActivity)
            setOnCheckedChangeListener { _, on -> onRootToggle(on) }
        }
        toggle = Button(this).apply { setOnClickListener { onToggle() } }
        bar.addView(status, LinearLayout.LayoutParams(0, WRAP_CONTENT, 1f))
        bar.addView(rootSwitch)
        bar.addView(toggle)

        placeholder = TextView(this).apply {
            setTextColor(Color.parseColor("#8A9BB0"))
            textSize = 15f
            gravity = Gravity.CENTER
            setPadding((24 * dp).toInt(), 0, (24 * dp).toInt(), 0)
            text = "Tap Start to run PirateTunnel.\n\nIt keeps running in the background (also after a reboot) until you stop it."
        }
        web = WebView(this).apply {
            setBackgroundColor(bg)
            settings.javaScriptEnabled = true
            settings.domStorageEnabled = true
            webViewClient = object : WebViewClient() {
                override fun shouldOverrideUrlLoading(view: WebView, req: WebResourceRequest): Boolean {
                    val u = req.url
                    if (u.host == "127.0.0.1") return false
                    openExternal(u)
                    return true
                }
            }
            setDownloadListener { url, _, _, _, _ -> openExternal(Uri.parse(url)) }
            visibility = View.GONE
        }

        setContentView(LinearLayout(this).apply {
            orientation = LinearLayout.VERTICAL
            setBackgroundColor(bg)
            fitsSystemWindows = true
            addView(bar, LinearLayout.LayoutParams(MATCH_PARENT, WRAP_CONTENT))
            addView(placeholder, LinearLayout.LayoutParams(MATCH_PARENT, 0, 1f))
            addView(web, LinearLayout.LayoutParams(MATCH_PARENT, 0, 1f))
        })
        askPermissions()
        render()
    }

    override fun onResume() {
        super.onResume()
        poll()
    }

    override fun onPause() {
        super.onPause()
        ui.removeCallbacksAndMessages(null)
    }

    @Deprecated("Deprecated in Java")
    override fun onBackPressed() {
        if (web.visibility == View.VISIBLE && web.canGoBack()) web.goBack() else super.onBackPressed()
    }

    private fun poll() {
        thread {
            val p = Panel.probe()
            val isUp = p != null
            ui.post {
                up = isUp
                system = p?.systemService == true
                panelVersion = p?.version ?: ""
                // A system service (Magisk module) owns the panel: the app is only a viewer.
                if (system && Panel.wanted(this)) PanelService.stop(this)
                render()
                if (isUp && !loaded) {
                    loaded = true
                    web.loadUrl(Panel.LOCAL_URL)
                    showFirstLogin()
                }
                if (!isUp) loaded = false
            }
        }
        ui.postDelayed({ poll() }, 3000)
    }

    private fun render() {
        val wanted = Panel.wanted(this)
        status.text = when {
            up && system -> "● Running · system service" + (if (panelVersion.isNotEmpty()) " v$panelVersion" else "")
            up -> "● Running"
            wanted -> "Starting…"
            else -> "Stopped"
        }
        status.setTextColor(Color.parseColor(if (up) "#1FB6FF" else if (wanted) "#F2C94C" else "#8A9BB0"))
        toggle.text = if (wanted) "Stop" else "Start"
        toggle.visibility = if (system) View.GONE else View.VISIBLE
        rootSwitch.visibility = if (system) View.GONE else View.VISIBLE
        web.visibility = if (up) View.VISIBLE else View.GONE
        placeholder.visibility = if (up) View.GONE else View.VISIBLE
    }

    private fun onToggle() {
        if (Panel.wanted(this)) {
            PanelService.stop(this)
            loaded = false
        } else {
            askBatteryExemption()
            PanelService.start(this)
        }
        render()
    }

    private fun onRootToggle(on: Boolean) {
        if (!on) {
            restartWith(false)
            return
        }
        rootSwitch.isEnabled = false
        thread {
            val ok = Panel.hasRoot()
            ui.post {
                rootSwitch.isEnabled = true
                if (ok) {
                    restartWith(true)
                } else {
                    rootSwitch.isChecked = false
                    Toast.makeText(this, "No root access (allow it in Magisk), running without root", Toast.LENGTH_LONG).show()
                }
            }
        }
    }

    private fun restartWith(root: Boolean) {
        if (Panel.useRoot(this) == root) return
        val wasRunning = Panel.wanted(this)
        if (wasRunning) PanelService.stop(this)
        Panel.setUseRoot(this, root)
        getSharedPreferences("panel", MODE_PRIVATE).edit().remove("loginShown").apply()
        loaded = false
        if (wasRunning) ui.postDelayed({ PanelService.start(this) }, 1500)
        Toast.makeText(this, if (root) "Root mode: all features" else "Without root: core features", Toast.LENGTH_SHORT).show()
    }

    private fun showFirstLogin() {
        val p = Panel.prefs(this)
        if (p.getBoolean("loginShown", false)) return
        thread {
            val login = Panel.initialLogin(this) ?: return@thread
            ui.post {
                p.edit().putBoolean("loginShown", true).apply()
                AlertDialog.Builder(this)
                    .setTitle("Your login details")
                    .setMessage("$login\n\nWrite these down. Change the password in the panel under Settings.")
                    .setPositiveButton("Copy") { _, _ ->
                        getSystemService(ClipboardManager::class.java).setPrimaryClip(ClipData.newPlainText("login", login))
                    }
                    .setNegativeButton("Close", null)
                    .show()
            }
        }
    }

    private fun openExternal(u: Uri) {
        try { startActivity(Intent(Intent.ACTION_VIEW, u)) } catch (_: Exception) {}
    }

    private fun askPermissions() {
        val want = mutableListOf<String>()
        if (Build.VERSION.SDK_INT >= 33) want += Manifest.permission.POST_NOTIFICATIONS
        // Wi-Fi name (SSID) is only visible to apps with location access.
        want += Manifest.permission.ACCESS_FINE_LOCATION
        val missing = want.filter { checkSelfPermission(it) != PackageManager.PERMISSION_GRANTED }
        if (missing.isNotEmpty()) requestPermissions(missing.toTypedArray(), 1)
    }

    @SuppressLint("BatteryLife")
    private fun askBatteryExemption() {
        val pm = getSystemService(PowerManager::class.java)
        if (!pm.isIgnoringBatteryOptimizations(packageName)) {
            try {
                startActivity(Intent(Settings.ACTION_REQUEST_IGNORE_BATTERY_OPTIMIZATIONS, Uri.parse("package:$packageName")))
            } catch (_: Exception) {}
        }
    }
}
