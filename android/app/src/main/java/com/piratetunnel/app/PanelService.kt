package com.piratetunnel.app

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.app.Service
import android.content.Context
import android.content.Intent
import android.content.IntentFilter
import android.content.pm.ServiceInfo
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.net.wifi.WifiManager
import android.os.BatteryManager
import android.os.Build
import android.os.IBinder
import android.os.PowerManager
import android.util.Log
import org.json.JSONArray
import org.json.JSONObject
import java.io.File
import java.net.Inet4Address

/**
 * Foreground service that keeps the panel process alive, restarts it when it
 * exits (crash or self-update) and, without root, feeds it battery and Wi-Fi
 * info it cannot read itself.
 */
class PanelService : Service() {

    @Volatile private var running = false
    @Volatile private var proc: Process? = null
    private var worker: Thread? = null
    private var wakeLock: PowerManager.WakeLock? = null
    private var wifiLock: WifiManager.WifiLock? = null

    override fun onBind(intent: Intent?): IBinder? = null

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent?.action == ACTION_STOP) {
            Panel.setWanted(this, false)
            stopSelf()
            return START_NOT_STICKY
        }
        startForegroundCompat()
        if (!running) {
            running = true
            acquireLocks()
            worker = Thread({ loop() }, "panel-supervisor").apply { start() }
        }
        return START_STICKY
    }

    override fun onDestroy() {
        running = false
        worker?.interrupt()
        killPanel()
        wakeLock?.let { if (it.isHeld) it.release() }
        wifiLock?.let { if (it.isHeld) it.release() }
        super.onDestroy()
    }

    private fun loop() {
        var backoff = 2000L
        while (running) {
            // Another panel (e.g. the Magisk module) already serves the port: just watch it.
            if (proc == null && Panel.isUp()) {
                sleepQuiet(15000)
                continue
            }
            val started = System.currentTimeMillis()
            try {
                proc = launch()
                val feeder = if (!Panel.useRoot(this)) Thread({ feedDeviceInfo() }, "device-info").apply { start() } else null
                val code = proc!!.waitFor()
                feeder?.interrupt()
                Log.i(TAG, "panel exited with $code")
            } catch (e: InterruptedException) {
                break
            } catch (e: Exception) {
                Log.e(TAG, "panel start failed", e)
            }
            proc = null
            if (!running) break
            backoff = if (System.currentTimeMillis() - started > 60000) 2000L else minOf(backoff * 2, 60000L)
            sleepQuiet(backoff)
        }
    }

    private fun launch(): Process {
        val bin = Panel.binary(this).absolutePath
        val dir = Panel.dataDir(this)
        return if (Panel.useRoot(this)) {
            ProcessBuilder("su", "-c", "mkdir -p $dir && exec $bin -dir $dir")
        } else {
            writeDeviceInfo(dir)
            ProcessBuilder(bin, "-dir", dir)
        }.redirectErrorStream(true).redirectOutput(File("/dev/null")).start()
    }

    private fun killPanel() {
        val p = proc ?: return
        if (Panel.useRoot(this)) {
            Thread { Panel.su("kill \$(cat ${Panel.ROOT_DIR}/piratetunnel.pid) 2>/dev/null") }.start()
        }
        p.destroy()
        proc = null
    }

    // ---------- device info for no-root mode ----------

    private fun feedDeviceInfo() {
        val dir = Panel.dataDir(this)
        while (running && proc != null) {
            try {
                writeDeviceInfo(dir)
                Thread.sleep(10000)
            } catch (e: InterruptedException) {
                return
            } catch (e: Exception) {
                Log.w(TAG, "device info", e)
            }
        }
    }

    @Suppress("DEPRECATION")
    private fun writeDeviceInfo(dir: String) {
        val j = JSONObject()
        j.put("time", System.currentTimeMillis())
        registerReceiver(null, IntentFilter(Intent.ACTION_BATTERY_CHANGED))?.let { b ->
            val level = b.getIntExtra(BatteryManager.EXTRA_LEVEL, -1)
            val scale = b.getIntExtra(BatteryManager.EXTRA_SCALE, 100)
            if (level >= 0) j.put("batt_level", level * 100 / maxOf(scale, 1))
            j.put("batt_temp", b.getIntExtra(BatteryManager.EXTRA_TEMPERATURE, 0) / 10.0)
            j.put("batt_status", when (b.getIntExtra(BatteryManager.EXTRA_STATUS, 0)) {
                BatteryManager.BATTERY_STATUS_CHARGING -> "Charging"
                BatteryManager.BATTERY_STATUS_DISCHARGING -> "Discharging"
                BatteryManager.BATTERY_STATUS_FULL -> "Full"
                BatteryManager.BATTERY_STATUS_NOT_CHARGING -> "Not charging"
                else -> "Unknown"
            })
            j.put("batt_health", when (b.getIntExtra(BatteryManager.EXTRA_HEALTH, 0)) {
                BatteryManager.BATTERY_HEALTH_GOOD -> "Good"
                BatteryManager.BATTERY_HEALTH_OVERHEAT -> "Overheat"
                BatteryManager.BATTERY_HEALTH_DEAD -> "Dead"
                BatteryManager.BATTERY_HEALTH_COLD -> "Cold"
                else -> "Unknown"
            })
            j.put("plugged", when (b.getIntExtra(BatteryManager.EXTRA_PLUGGED, 0)) {
                BatteryManager.BATTERY_PLUGGED_AC -> "AC"
                BatteryManager.BATTERY_PLUGGED_USB -> "USB"
                BatteryManager.BATTERY_PLUGGED_WIRELESS -> "Wireless"
                else -> ""
            })
            b.getStringExtra(BatteryManager.EXTRA_TECHNOLOGY)?.let { j.put("batt_tech", it) }
            val mv = b.getIntExtra(BatteryManager.EXTRA_VOLTAGE, 0)
            if (mv > 0) j.put("batt_voltage", mv / 1000.0)
            if (Build.VERSION.SDK_INT >= 34) {
                val cyc = b.getIntExtra(BatteryManager.EXTRA_CYCLE_COUNT, -1)
                if (cyc >= 0) j.put("batt_cycles", cyc)
            }
        }
        getSystemService(BatteryManager::class.java)?.let { bm ->
            val ua = bm.getIntProperty(BatteryManager.BATTERY_PROPERTY_CURRENT_AVERAGE)
            val un = bm.getIntProperty(BatteryManager.BATTERY_PROPERTY_CURRENT_NOW)
            val cur = if (ua != 0 && ua != Int.MIN_VALUE) ua else un
            // reported in microampere on most phones, milliampere on a few
            if (cur != 0 && cur != Int.MIN_VALUE) j.put("batt_current_ma", if (kotlin.math.abs(cur) > 20000) cur / 1000 else cur)
            val cc = bm.getIntProperty(BatteryManager.BATTERY_PROPERTY_CHARGE_COUNTER)
            if (cc > 0 && cc != Int.MIN_VALUE) j.put("batt_charge_mah", cc / 1000)
        }
        val cm = getSystemService(ConnectivityManager::class.java)
        val wifiNet = cm.allNetworks.firstOrNull {
            cm.getNetworkCapabilities(it)?.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) == true
        }
        if (wifiNet != null) {
            j.put("wifi_up", true)
            cm.getLinkProperties(wifiNet)?.let { lp ->
                lp.linkAddresses.map { it.address }.firstOrNull { it is Inet4Address }?.let { j.put("local_ip", it.hostAddress) }
                lp.routes.firstOrNull { it.isDefaultRoute && it.gateway is Inet4Address }?.let { j.put("gateway", it.gateway?.hostAddress) }
                j.put("dns", JSONArray(lp.dnsServers.filterIsInstance<Inet4Address>().map { it.hostAddress }))
            }
            val wm = applicationContext.getSystemService(WifiManager::class.java)
            wm.connectionInfo?.let { wi ->
                val ssid = wi.ssid?.trim('"')
                if (ssid != null && ssid != "<unknown ssid>") j.put("ssid", ssid)
                j.put("rssi", wi.rssi)
                j.put("link_mbps", wi.linkSpeed)
                j.put("freq_mhz", wi.frequency)
            }
        } else {
            j.put("wifi_up", false)
        }
        val f = File(dir, "device.json")
        val tmp = File(dir, "device.json.tmp")
        tmp.writeText(j.toString())
        tmp.renameTo(f)
    }

    // ---------- foreground notification and locks ----------

    private fun startForegroundCompat() {
        val nm = getSystemService(NotificationManager::class.java)
        nm.createNotificationChannel(NotificationChannel(CHANNEL, "PirateTunnel", NotificationManager.IMPORTANCE_LOW))
        val open = PendingIntent.getActivity(this, 0, Intent(this, MainActivity::class.java), PendingIntent.FLAG_IMMUTABLE)
        val stop = PendingIntent.getService(this, 1, Intent(this, PanelService::class.java).setAction(ACTION_STOP), PendingIntent.FLAG_IMMUTABLE)
        val n = Notification.Builder(this, CHANNEL)
            .setSmallIcon(R.drawable.ic_notify)
            .setContentTitle("PirateTunnel is running")
            .setContentText(if (Panel.useRoot(this)) "Root mode · tap to open" else "Tap to open the panel")
            .setContentIntent(open)
            .addAction(Notification.Action.Builder(null, "Stop", stop).build())
            .setOngoing(true)
            .build()
        if (Build.VERSION.SDK_INT >= 34) {
            startForeground(1, n, ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE)
        } else {
            startForeground(1, n)
        }
    }

    @Suppress("DEPRECATION")
    private fun acquireLocks() {
        wakeLock = getSystemService(PowerManager::class.java)
            .newWakeLock(PowerManager.PARTIAL_WAKE_LOCK, "PirateTunnel::cpu").apply { acquire() }
        val mode = if (Build.VERSION.SDK_INT >= 29) WifiManager.WIFI_MODE_FULL_LOW_LATENCY else WifiManager.WIFI_MODE_FULL_HIGH_PERF
        wifiLock = applicationContext.getSystemService(WifiManager::class.java)
            .createWifiLock(mode, "PirateTunnel::wifi").apply { acquire() }
    }

    private fun sleepQuiet(ms: Long) {
        try { Thread.sleep(ms) } catch (_: InterruptedException) {}
    }

    companion object {
        private const val TAG = "PirateTunnel"
        private const val CHANNEL = "panel"
        const val ACTION_STOP = "com.piratetunnel.app.STOP"

        fun start(ctx: Context) {
            Panel.setWanted(ctx, true)
            ctx.startForegroundService(Intent(ctx, PanelService::class.java))
        }

        fun stop(ctx: Context) {
            Panel.setWanted(ctx, false)
            ctx.stopService(Intent(ctx, PanelService::class.java))
        }
    }
}
