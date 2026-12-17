package com.piratetunnel.app

import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent

/** Starts the panel after a reboot or app update, if it was running before. */
class BootReceiver : BroadcastReceiver() {
    override fun onReceive(ctx: Context, intent: Intent) {
        if (Panel.wanted(ctx)) PanelService.start(ctx)
    }
}
