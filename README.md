<p align="center"><img src="docs/logo.png" width="300" alt="PirateTunnel"></p>

<h1 align="center">PirateTunnel</h1>

<p align="center">
Turn a spare Android phone into an always-on <b>HTTP + SOCKS5 proxy</b> with its own <b>web control panel</b>.<br>
Users and ports, live monitoring, speed test, Telegram alerts and phone care that keep it healthy 24/7.
</p>

<p align="center">
<a href="../../releases/latest"><b>Download the latest release</b></a>
</p>

---

<p align="center">
  <img src="docs/screenshots/02-dashboard.png" width="250" alt="Dashboard">
  <img src="docs/screenshots/06-users.png" width="250" alt="Users">
  <img src="docs/screenshots/07-maintenance.png" width="250" alt="Phone care">
</p>

## What it does

Put an old phone on any Wi-Fi network, plug it into a charger and it becomes a proxy exit for that
network. You and your apps connect to `http://user:pass@<public-ip>:21128` or
`socks5h://user:pass@<public-ip>:21080`, and the traffic leaves through that Wi-Fi connection.

Everything is managed from a mobile-friendly web panel that runs **on the phone itself**. No
server, no cloud account, no tracking.

## Features

| | |
|---|---|
| **Proxies** | HTTP (CONNECT + plain) and SOCKS5 (remote DNS, `socks5h://`). Add as many listeners and ports as you like. Changes apply live, without dropping other connections. |
| **Users** | Username/password per user, enable/disable, choose which listeners each user may use, traffic counters, copyable proxy URLs. |
| **User limits** | Per user: data per month (GB, resets on the 1st), max speed (Mbit/s), max connections at once, expiry date. Alerts at 90% and 100% of the data limit and before/after expiry; "reset this month" button. |
| **Proxy self-check** | Every few minutes the panel tests each proxy through itself. If one does not answer while the internet works, it is restarted and you get an alert. |
| **Battery mode** | When the charger is disconnected (e.g. a power cut) the panel works lighter: self-check at most every 15 minutes, no scheduled speed tests, status refresh every 30 s. On by default. |
| **Reports** | Daily or weekly summary in Telegram/ntfy: time online, outages, restarts, traffic per user, battery and speed tests. |
| **Backup & restore** | All settings in one file (optionally password-encrypted with AES-256), to move to another phone or undo a mistake. |
| **IP allowlist** | Optionally limit a listener to certain client IPs or ranges. |
| **Dashboard** | Battery and CPU temperature, charge state, Wi-Fi network and signal, public IP, connections, throughput, memory, 24-hour charts and a plain-language health banner. |
| **Battery health** | Capacity left compared to new (e.g. 4600 of 4800 mAh), rating (Excellent / Good / Worn / Replace soon), charge cycles, age, voltage, current, internal resistance and estimated hours on battery. Alert when the battery wears out or reports a problem. Most details need root; without root you get health, cycles (Android 14+), voltage and current. |
| **Speed test** | Download, upload and ping from the phone (Cloudflare with automatic fallbacks; optional official Speedtest.net/Ookla engine after you accept its terms). Can run on a schedule (e.g. every night) and alert you when the line is much slower than usual. |
| **Alerts** | Telegram bot (set up from the panel, private allowlist of Telegram user IDs, `/status`, `/battery`, `/ip`, `/speedtest`, `/report`, `/help`, user management (`/users`, `/adduser`, `/set`, `/deluser`), plus `/restart`, `/wifi` and `/reboot` with a confirm button; the commands appear in Telegram's `/` menu for allowed users only) and/or [ntfy](https://ntfy.sh) push: overheating, charger unplugged, Wi-Fi lost, battery worn out, public IP changed, new Wi-Fi network (with router instructions), outage report when back online, phone restarted, proxy errors, updates. |
| **Phone care** *(root)* | Charge limit (default: stop at 60%, resume at 50%), pause charging when hot, daily cleanup of caches and logs, Wi-Fi watchdog, block automatic OTA updates, eco CPU mode, disable unneeded apps. |
| **Frida** *(root)* | Start/stop `frida-server` from the panel, always with TLS + token, auto-stop timer, ready-to-copy commands. |
| **Updates** | One-tap update from GitHub releases (SHA-256 verified). |

## Screenshots

> All screenshots and the video use demo data: example users and passwords, documentation IP
> addresses (`203.0.113.x`, `198.51.100.x`) and a made-up Wi-Fi name.

| | | |
|:-:|:-:|:-:|
| <img src="docs/screenshots/01-login.png" width="240"><br>**Login** | <img src="docs/screenshots/02-dashboard.png" width="240"><br>**Dashboard** | <img src="docs/screenshots/03-dashboard-charts.png" width="240"><br>**24-hour charts** |
| <img src="docs/screenshots/04-speedtest.png" width="240"><br>**Speed test** | <img src="docs/screenshots/05-proxies.png" width="240"><br>**Proxy listeners** | <img src="docs/screenshots/06-users.png" width="240"><br>**Users and proxy URLs** |
| <img src="docs/screenshots/07-maintenance.png" width="240"><br>**Phone care (root)** | <img src="docs/screenshots/08-frida.png" width="240"><br>**Frida (root)** | <img src="docs/screenshots/09-alerts.png" width="240"><br>**Alerts: ntfy + Telegram** |
| <img src="docs/screenshots/10-settings.png" width="240"><br>**Settings and update** | | |

## Video walkthrough

A 30-second tour: sign in, dashboard, speed test, proxies, users, phone care, Frida, alerts and settings.

<p align="center"><img src="docs/walkthrough.gif" width="300" alt="Walkthrough"></p>

[Download the walkthrough as MP4](docs/walkthrough.mp4)

## Root or no root?

PirateTunnel works on **any Android 8+ phone**. Root unlocks the phone-care features.

| Feature | No root (app) | Root (app in root mode, or Magisk module) |
|---|:-:|:-:|
| HTTP/SOCKS5 proxies, users, ports, allowlists | ✅ | ✅ |
| Web panel, speed test, Telegram/ntfy alerts | ✅ | ✅ |
| Battery %, battery temperature, Wi-Fi info, public IP | ✅ | ✅ |
| Battery health: health, cycles, voltage, current | ✅ | ✅ |
| Battery health: capacity vs. new, health index, age, resistance | — | ✅ |
| CPU temperature | — | ✅ |
| Charge limit, heat pause, cleanup, Wi-Fi watchdog, OTA block, eco CPU, app disabling | — | ✅ |
| Reboot / reconnect Wi-Fi from the panel, Frida | — | ✅ |
| One-tap self-update | via new APK | ✅ |

## Install

### Option A: Android app (easiest, root optional)

1. Download `PirateTunnel-<version>.apk` from the [latest release](../../releases/latest) and install it.
2. Open **PirateTunnel** and tap **Start**. Allow notifications, location (only needed to show the
   Wi-Fi name) and "ignore battery optimisation", so Android never stops it.
3. Your login details are shown once. **Write them down.**
4. Rooted phone? Switch **Root** on in the top bar to unlock all features.

The panel keeps running in the background and starts again after a reboot.

### Option B: Magisk module (rooted phones, no app needed)

1. Download `piratetunnel-magisk-<version>.zip` from the [latest release](../../releases/latest).
2. Magisk → Modules → Install from storage → pick the zip → reboot.
3. Find your login in `/data/adb/piratetunnel/initial-admin-password.txt`
   (`adb shell su -c cat /data/adb/piratetunnel/initial-admin-password.txt`).

Updates: through the panel (Settings → Update) or the Magisk app.

> Use **either** the app **or** the Magisk module on one phone, not both (they use the same ports).
> If the module is running, the app detects it and simply shows its panel.

## First steps

1. Open the panel:
   - on the phone itself: in the app, or at `http://127.0.0.1:21444`
   - from another device on the same Wi-Fi: `https://<phone-lan-ip>:21443`
     (self-signed certificate: tap *Advanced → Proceed*)
2. Log in with the details from the first start, then **change the admin password** (Settings).
3. Go to **Users** and create your own proxy user (a random one called `proxy` is created on first start).
4. Copy a proxy URL from the Users tab and test it.

## Reaching it from the internet

The phone sits behind the router of the network it is on. To use the proxy from outside:

1. Give the phone a **fixed LAN IP** in the router (DHCP reservation).
2. **Forward TCP ports** to that IP:

   | Port | Purpose | Forward? |
   |---|---|---|
   | 21128 | HTTP proxy | yes |
   | 21080 | SOCKS5 proxy | yes |
   | 21443 | Web panel (HTTPS) | optional, only if you want remote control |
   | 21042 | Frida (root, off by default) | only if you use it |
   | 21444 | Local panel (HTTP, phone only) | **never** |

3. Check that the router has a real public IP (not CGNAT, e.g. not starting with `100.64.`–`100.127.`).
4. The panel shows the current public IP and alerts you when it changes.

All ports can be changed in the panel. Keep them below 32768: Android uses 32768–60999 for its own
outgoing connections.

## Security

- **Use long, unique passwords** for the admin login and every proxy user. An open proxy port is
  scanned within minutes.
- Use the per-listener **IP allowlist** if you know where your clients connect from.
- Only forward the panel port (21443) if you need remote control. Five failed logins block an IP
  for 15 minutes.
- The Telegram bot only answers Telegram user IDs on your allowlist.
- Frida gives full control of the phone: it always uses TLS + a token, stops automatically after a
  few hours by default, and you should only forward its port while you use it.

## Telegram alerts

Panel → **Alerts** → Telegram:

1. Tap **Open @BotFather**, send `/newbot`, copy the token.
2. Paste it into the panel and tap **Connect**.
3. Tap **Open your bot** and press **Start**. Done: your account is added to the allowlist.

Add more people by Telegram user ID, or approve them from the "tried to use the bot" list.

**Moving the phone to another place?** As soon as it joins a new Wi-Fi network it sends a message with
the network name, its LAN IP and public IP, and exactly which TCP ports to forward on the new router.

**Commands:** type `/` in the chat to see them. `/status`, `/battery`, `/ip`, `/speedtest` and
`/report` answer right away. `/restart` (proxies), `/wifi` (reconnect) and `/reboot` first ask for
confirmation with a button that works for 2 minutes, so nothing happens by accident.

**Proxy users from Telegram:** `/users` lists every user with this month's usage; tap one for a
menu with buttons to enable/disable, generate a new password, set the data limit, speed, max
connections or expiry date, reset this month's counter or delete (with confirmation). The menu also
shows the user's ready-to-use proxy URLs. Text commands do the same:

| Command | Example |
|---|---|
| `/adduser name [password]` | `/adduser alice` (a strong password is generated) |
| `/set name field value` | `/set alice quota 50`, `/set alice speed 20`, `/set alice conns 5`, `/set alice days 30` (0 = never), `/set alice password …`, `/set alice note office`, `/set alice enabled off` |
| `/deluser name` | asks for confirmation first |
| `/user name` | opens the menu of one user |

Proxy passwords appear in your Telegram chat, so only allow people you trust on the bot.

**Reports:** Alerts → *Reports* sends a daily or weekly summary: percentage online, outages,
restarts, proxy self-check results, traffic per user (with monthly limits), battery and speed tests.

**Outages:** without internet the phone cannot reach Telegram, so alerts are kept on the phone and
delivered as soon as it is back online (marked with the time they happened), followed by a
"back online after …" summary. You also get a message when the phone itself has restarted.

## User limits

Users → *Edit*:

| Limit | What happens |
|---|---|
| Data per month (GB) | Up + down traffic is counted per calendar month and kept across restarts and updates. At 90% you get an alert; at 100% the user's connections stop and new ones get *"monthly data limit reached"* until the 1st (or until you tap *Reset this month*). |
| Max speed (Mbit/s) | Per direction, shared by all connections of that user. |
| Max connections | New connections above this number get *"too many connections"*. |
| Expires on | From that day on the user can no longer connect. You get an alert 3 days before and on the day itself. |

HTTP clients see the reason in a `403` answer; SOCKS5 clients get an authentication failure.

## Backup and restore

Settings → *Backup & restore* → *Download backup*. The file holds every setting, including user
passwords, the Telegram token and the admin login, so give it a password: it is then encrypted with
AES-256-GCM (key from PBKDF2-SHA256). *Restore* on the same or another phone replaces all settings
with those from the file; proxies restart and the admin login becomes the one from the backup.

## Updating

- **Root / Magisk:** Settings → Update → *Install update*. The panel downloads the new binary from
  the GitHub release, verifies its SHA-256 checksum, swaps it in and restarts (about 5 seconds).
- **App without root:** Settings → Update shows a *Download new APK* button.

The panel checks for updates every 12 hours and can alert you when a new version is out.

## Building from source

Requirements: Go 1.24+, JDK 17+, Android SDK (platform 36), Python 3.

```bash
git clone https://github.com/PirataSuSardu/pirate-tunnel
cd pirate-tunnel
# optional: android/keystore.properties with storeFile/storePassword/keyAlias/keyPassword for a signed APK
./scripts/build.sh          # REPO=you/your-fork ./scripts/build.sh for a fork's update channel
ls dist/
```

`dist/` then contains the APK, the Magisk module, the stand-alone binaries
(`piratetunnel-linux-{arm64,armv7,amd64}`), `update.json` and `SHA256SUMS`.

Run the panel binary directly (e.g. via adb as root):

```bash
adb push dist/piratetunnel-linux-arm64 /data/local/tmp/piratetunnel
adb shell su -c 'mkdir -p /data/adb/piratetunnel && cp /data/local/tmp/piratetunnel /data/adb/piratetunnel/ && chmod 755 /data/adb/piratetunnel/piratetunnel'
adb shell su -c '/data/adb/piratetunnel/piratetunnel -dir /data/adb/piratetunnel'
```

Flags: `-dir <path>` data directory, `-reset-admin` print a new admin password, `-version`.

### Project layout

```
server/    Go panel + proxy (single static binary, no dependencies, UI embedded)
android/   Android app: foreground service that runs the binary, WebView for the panel
magisk/    Magisk module template
scripts/   build.sh: builds everything into dist/
```

## FAQ

**Does traffic go through the phone's mobile data?** No, through the network the phone is
connected to (Wi-Fi). If Wi-Fi drops, Android may switch to mobile data; turn mobile data off
(Maintenance tab with root, or Android settings) if that must never happen.

**How fast is it?** Usually limited by the upload speed of the internet line, because traffic comes
in and goes out over the same connection. A recent phone easily handles a few hundred Mbit/s.

**Will the battery swell?** Phones that sit at 100% on a charger for months can. Use the charge
limit (root) or Android's own *Battery → Charging optimisation / Limit to 80%*.

**Why 60/50% and not 80% or a full 10→100% cycle?** Lithium batteries age fastest when they sit
full (high voltage, especially when warm) and when they run deep down. Full 10→100% cycles hit
both ends and add a full charge cycle every day or two. Holding the battery in a small window in
the middle keeps the voltage low and the wear minimal; the phone runs mostly from the charger.
With root, PirateTunnel stops charging at 60% and resumes at 50% by default (changeable under
*Maintenance → Charge limit*). The trade-off: on a power cut the phone runs for roughly half a
day instead of a full day. Existing installs keep their own setting after an update.

**I lost the admin password.** Root: run the binary with `-reset-admin`. App without root:
*Settings → Apps → PirateTunnel → Storage → Clear data* (this resets everything).

## Disclaimer

PirateTunnel is a tool for routing **your own** traffic through **a network you are allowed to use**.
Respect the terms of your internet provider and of the services you access. You are responsible for
how you use it.

## License

[MIT](LICENSE)
