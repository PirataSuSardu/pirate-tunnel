package com.piratetunnel.app

import android.content.Context
import java.io.File
import java.net.HttpURLConnection
import java.net.URL
import java.util.concurrent.TimeUnit

/** Shared helpers: where the panel lives, root detection, health checks. */
object Panel {
    const val LOCAL_URL = "http://127.0.0.1:21444/"
    const val ROOT_DIR = "/data/adb/piratetunnel"

    private const val PREFS = "panel"

    fun prefs(ctx: Context) = ctx.getSharedPreferences(PREFS, Context.MODE_PRIVATE)

    /** User wants the panel running (start on boot, restart when it exits). */
    fun wanted(ctx: Context) = prefs(ctx).getBoolean("wanted", false)
    fun setWanted(ctx: Context, v: Boolean) = prefs(ctx).edit().putBoolean("wanted", v).apply()

    /** Run the panel as root (all features) when su is available. */
    fun useRoot(ctx: Context) = prefs(ctx).getBoolean("root", false)
    fun setUseRoot(ctx: Context, v: Boolean) = prefs(ctx).edit().putBoolean("root", v).apply()

    fun binary(ctx: Context) = File(ctx.applicationInfo.nativeLibraryDir, "libpiratetunnel.so")

    /** Data directory: app storage without root, the shared Magisk directory with root. */
    fun dataDir(ctx: Context): String =
        if (useRoot(ctx)) ROOT_DIR else File(ctx.filesDir, "panel").apply { mkdirs() }.absolutePath

    /** True when `su` grants root (asks Magisk the first time). */
    fun hasRoot(): Boolean = try {
        val p = ProcessBuilder("su", "-c", "id -u").redirectErrorStream(true).start()
        val ok = p.waitFor(15, TimeUnit.SECONDS)
        ok && p.inputStream.bufferedReader().readText().trim() == "0"
    } catch (e: Exception) {
        false
    }

    fun su(cmd: String): String = try {
        val p = ProcessBuilder("su", "-c", cmd).redirectErrorStream(true).start()
        p.waitFor(15, TimeUnit.SECONDS)
        p.inputStream.bufferedReader().readText()
    } catch (e: Exception) {
        ""
    }

    /** Does a panel answer on the local port? */
    fun isUp(): Boolean = try {
        val c = URL(LOCAL_URL + "api/me").openConnection() as HttpURLConnection
        c.connectTimeout = 1500
        c.readTimeout = 1500
        val code = c.responseCode
        c.disconnect()
        code in 200..499
    } catch (e: Exception) {
        false
    }

    /** Panel state: null = not running; systemService = runs outside the app (Magisk module). */
    data class Probe(val version: String, val systemService: Boolean)

    fun probe(): Probe? = try {
        val c = URL(LOCAL_URL + "api/ping").openConnection() as HttpURLConnection
        c.connectTimeout = 1500
        c.readTimeout = 1500
        if (c.responseCode == 200) {
            val j = org.json.JSONObject(c.inputStream.bufferedReader().readText())
            c.disconnect()
            Probe(j.optString("version"), j.optBoolean("system_service"))
        } else {
            c.disconnect()
            // older panels without /api/ping
            if (isUp()) Probe("", false) else null
        }
    } catch (e: Exception) {
        null
    }

    /** First-run login details written by the panel (null once the file is gone). */
    fun initialLogin(ctx: Context): String? {
        val path = dataDir(ctx) + "/initial-admin-password.txt"
        val txt = if (useRoot(ctx)) su("cat $path 2>/dev/null") else File(path).takeIf { it.exists() }?.readText()
        return txt?.trim()?.takeIf { it.isNotEmpty() }
    }
}
