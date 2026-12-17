package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Telegram: alerts to a chat, plus a few read-only commands from that chat only.

type Telegram struct {
	connMu  sync.Mutex
	conn    ConnectState
	pending []TGPending // recent messages from users that are not allowed
	warned  map[int64]bool
	store   *Store
	mgr     *Manager
	mon     *Monitor
	speed   *SpeedTest
	cl      *http.Client
	rep     *Reporter
	askMu   sync.Mutex
	asks    map[string]tgAsk // confirmation buttons waiting for a tap
	cmdMu   sync.Mutex
	cmdSig  string
	cmdIDs  []string
}

func NewTelegram(store *Store, mgr *Manager) *Telegram {
	return &Telegram{store: store, mgr: mgr,
		cl: &http.Client{Timeout: 70 * time.Second, Transport: &http.Transport{DialContext: mgr.dialer.DialContext}}}
}

func (t *Telegram) call(token, method string, params url.Values, out any) error {
	resp, err := t.cl.PostForm("https://api.telegram.org/bot"+token+"/"+method, params)
	if err != nil {
		// never leak the token in errors
		return errors.New(strings.ReplaceAll(err.Error(), token, "***"))
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var r struct {
		OK          bool            `json:"ok"`
		Description string          `json:"description"`
		Result      json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return fmt.Errorf("telegram: %s", resp.Status)
	}
	if !r.OK {
		return fmt.Errorf("telegram: %s", r.Description)
	}
	if out != nil {
		return json.Unmarshal(r.Result, out)
	}
	return nil
}

type TGPending struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Text string `json:"text"`
	Time int64  `json:"time"`
}

// Send broadcasts to the connected chat and every allowed user.
func (t *Telegram) Send(text string) error {
	a := t.store.Get().Alerts
	if a.TelegramToken == "" || a.TelegramChat == "" {
		return nil
	}
	seen := map[string]bool{}
	var firstErr error
	targets := []string{a.TelegramChat}
	for _, u := range a.TelegramUsers {
		targets = append(targets, u.ID)
	}
	for _, chat := range targets {
		if chat == "" || seen[chat] {
			continue
		}
		seen[chat] = true
		if err := t.SendTo(a.TelegramToken, chat, text); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (t *Telegram) SendTo(token, chat, text string) error {
	return t.call(token, "sendMessage", url.Values{
		"chat_id": {chat}, "text": {text}, "parse_mode": {"HTML"}, "disable_web_page_preview": {"true"},
	}, nil)
}

func (t *Telegram) Pending() []TGPending {
	t.connMu.Lock()
	defer t.connMu.Unlock()
	allowed := map[string]bool{}
	for _, u := range t.store.Get().Alerts.TelegramUsers {
		allowed[u.ID] = true
	}
	out := []TGPending{}
	for i := len(t.pending) - 1; i >= 0; i-- {
		if !allowed[t.pending[i].ID] {
			out = append(out, t.pending[i])
		}
	}
	return out
}

func tgName(first, last, user string) string {
	n := strings.TrimSpace(first + " " + last)
	if user != "" {
		n = strings.TrimSpace(n + " @" + user)
	}
	return n
}

type tgUpdate struct {
	UpdateID int64 `json:"update_id"`
	Message  *struct {
		Text string `json:"text"`
		From struct {
			ID        int64  `json:"id"`
			FirstName string `json:"first_name"`
			LastName  string `json:"last_name"`
			Username  string `json:"username"`
		} `json:"from"`
		Chat struct {
			ID        int64  `json:"id"`
			Title     string `json:"title"`
			FirstName string `json:"first_name"`
			Username  string `json:"username"`
		} `json:"chat"`
	} `json:"message"`
	Callback *struct {
		ID   string `json:"id"`
		Data string `json:"data"`
		From struct {
			ID int64 `json:"id"`
		} `json:"from"`
		Message *struct {
			MessageID int64 `json:"message_id"`
			Chat      struct {
				ID int64 `json:"id"`
			} `json:"chat"`
		} `json:"message"`
	} `json:"callback_query"`
}

// FindChat returns the chats that recently messaged the bot (for setup).
func (t *Telegram) FindChat(token string) ([]map[string]string, error) {
	var ups []tgUpdate
	if err := t.call(token, "getUpdates", url.Values{"timeout": {"0"}}, &ups); err != nil {
		return nil, err
	}
	seen := map[int64]bool{}
	out := []map[string]string{}
	for i := len(ups) - 1; i >= 0; i-- {
		m := ups[i].Message
		if m == nil || seen[m.Chat.ID] {
			continue
		}
		seen[m.Chat.ID] = true
		name := m.Chat.Title
		if name == "" {
			name = strings.TrimSpace(m.Chat.FirstName + " @" + m.Chat.Username)
		}
		out = append(out, map[string]string{"id": strconv.FormatInt(m.Chat.ID, 10), "name": name})
	}
	return out, nil
}

// Run long-polls for commands from the configured chat.
func (t *Telegram) Run() {
	var offset int64
	for {
		a := t.store.Get().Alerts
		t.migrateUsers(a)
		a = t.store.Get().Alerts
		t.syncCommands(a)
		if a.TelegramToken == "" || a.TelegramChat == "" || !a.TelegramCommands {
			time.Sleep(20 * time.Second)
			continue
		}
		var ups []tgUpdate
		err := t.call(a.TelegramToken, "getUpdates", url.Values{
			"timeout": {"50"}, "offset": {strconv.FormatInt(offset, 10)}, "allowed_updates": {`["message","callback_query"]`},
		}, &ups)
		if err != nil {
			time.Sleep(15 * time.Second)
			continue
		}
		allowed := map[string]bool{}
		for _, au := range a.TelegramUsers {
			allowed[au.ID] = true
		}
		for _, u := range ups {
			offset = u.UpdateID + 1
			if cb := u.Callback; cb != nil {
				go t.onButton(a.TelegramToken, allowed[strconv.FormatInt(cb.From.ID, 10)], cb.ID, cb.Data, cb.Message)
				continue
			}
			m := u.Message
			if m == nil || m.From.ID == 0 {
				continue
			}
			uid := strconv.FormatInt(m.From.ID, 10)
			chat := strconv.FormatInt(m.Chat.ID, 10)
			if !allowed[uid] {
				t.notAllowed(a.TelegramToken, m.From.ID, chat, tgName(m.From.FirstName, m.From.LastName, m.From.Username), m.Text)
				continue
			}
			cmd := strings.ToLower(strings.Fields(m.Text + " x")[0])
			if i := strings.Index(cmd, "@"); i > 0 {
				cmd = cmd[:i]
			}
			args := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(m.Text), strings.Fields(m.Text + " x")[0]))
			go t.handle(cmd, args, chat)
		}
	}
}

func (t *Telegram) statusText() string {
	s := t.mon.Current()
	wifi := "❌ disconnected"
	if s.WifiUp {
		wifi = fmt.Sprintf("%s (%d dBm)", s.SSID, s.RSSI)
	}
	plug := "🔌 " + s.Plugged
	if s.Plugged == "" {
		plug = "🔋 on battery"
	}
	up, errs := 0, 0
	for _, l := range t.mgr.States() {
		if l.Running {
			up++
		}
		if l.Error != "" {
			errs++
		}
	}
	lan := s.LocalIP
	if lan == "" {
		lan = "-"
	}
	txt := fmt.Sprintf("<b>PirateTunnel status</b>\n🌐 Public IP: <code>%s</code>\n🏠 LAN IP: <code>%s</code>\n📶 Wi-Fi: %s\n🌡 Battery %.1f°C · CPU %.1f°C\n🔋 %d%% · %s\n🔗 %d active connections · %d listeners up",
		s.PublicIP, lan, wifi, s.BattTemp, s.CPUTemp, s.BattLevel, plug, s.ActiveConns, up)
	if errs > 0 {
		txt += fmt.Sprintf("\n⛔ %d listener(s) failed to start", errs)
	}
	txt += fmt.Sprintf("\n⏱ Uptime %s", (time.Duration(s.UptimeSec) * time.Second).Truncate(time.Minute))
	return txt
}

func (t *Telegram) handle(cmd, args, chat string) {
	token := t.store.Get().Alerts.TelegramToken
	reply := func(txt string) { t.SendTo(token, chat, txt) }
	switch cmd {
	case "/start", "/help":
		txt := "Commands:"
		for _, c := range tgCommands {
			txt += "\n/" + c[0] + ": " + c[1]
		}
		reply(txt)
	case "/status":
		reply(t.statusText())
	case "/report":
		if t.rep != nil {
			reply("📋 <b>Report so far</b>\n" + htmlEsc(t.rep.Text()))
		}
	case "/users", "/user", "/adduser", "/deluser", "/set":
		t.userCommand(token, chat, cmd, args)
	case "/restart", "/wifi", "/reboot":
		t.ask(token, chat, cmd)
	case "/battery":
		reply(batteryText(ReadBattery(filepath.Dir(t.store.path))))
	case "/ip":
		reply("Public IP: <code>" + t.mon.Current().PublicIP + "</code>")
	case "/speedtest":
		if err := t.speed.Start(false); err != nil {
			reply("Speed test not started: " + err.Error())
			return
		}
		reply("⏳ Speed test started…")
		for t.speed.State().Running {
			time.Sleep(time.Second)
		}
		r := t.speed.State().Current
		if r.Error != "" {
			reply("Speed test failed: " + r.Error)
			return
		}
		reply(fmt.Sprintf("<b>Speed test</b>\n⬇️ %.0f Mbps\n⬆️ %.0f Mbps\n📡 Ping %.0f ms (jitter %.1f)\nServer %s", r.DownMbps, r.UpMbps, r.PingMs, r.JitterMs, r.Server))
	default:
		reply("Unknown command. Type / to see all commands, or /help")
	}
}

func tgAlertText(title, body, level string) string {
	icon := "ℹ️"
	switch level {
	case "warn":
		icon = "⚠️"
	case "ok":
		icon = "✅"
	}
	esc := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return fmt.Sprintf("%s <b>%s</b>\n%s", icon, esc.Replace(title), esc.Replace(body))
}

// ---------- guided connect: token -> "Start" in Telegram -> chat saved ----------

type ConnectState struct {
	Active  bool   `json:"active"`
	Bot     string `json:"bot"`  // bot username
	Link    string `json:"link"` // t.me deep link with start code
	Done    bool   `json:"done"`
	Chat    string `json:"chat"`
	Error   string `json:"error"`
	code    string
	expires time.Time
}

func (t *Telegram) ConnectStatus() ConnectState {
	t.connMu.Lock()
	defer t.connMu.Unlock()
	return t.conn
}

// Connect validates the token, saves it, and waits (max 10 min) for /start <code>.
func (t *Telegram) Connect(token string) (ConnectState, error) {
	var me struct {
		Username string `json:"username"`
	}
	if err := t.call(token, "getMe", url.Values{}, &me); err != nil {
		return ConnectState{}, errors.New("this bot token does not work: " + strings.TrimPrefix(err.Error(), "telegram: "))
	}
	b := make([]byte, 6)
	rand.Read(b)
	code := hex.EncodeToString(b)
	if _, err := t.store.Update(func(c *Config) error {
		c.Alerts.TelegramToken = token
		c.Alerts.TelegramChat = "" // pauses the command poller while connecting
		return nil
	}); err != nil {
		return ConnectState{}, err
	}
	st := ConnectState{Active: true, Bot: me.Username, Link: "https://t.me/" + me.Username + "?start=" + code,
		code: code, expires: time.Now().Add(10 * time.Minute)}
	t.connMu.Lock()
	t.conn = st
	t.connMu.Unlock()
	go t.waitStart(token, code)
	return st, nil
}

func (t *Telegram) waitStart(token, code string) {
	var offset int64
	// skip old messages
	var old []tgUpdate
	if t.call(token, "getUpdates", url.Values{"timeout": {"0"}, "offset": {"-1"}}, &old) == nil && len(old) > 0 {
		offset = old[len(old)-1].UpdateID + 1
	}
	for {
		t.connMu.Lock()
		cur := t.conn
		t.connMu.Unlock()
		if cur.code != code || !cur.Active {
			return // superseded or cancelled
		}
		if time.Now().After(cur.expires) {
			t.connMu.Lock()
			t.conn.Active, t.conn.Error = false, "timed out: tap Connect again"
			t.connMu.Unlock()
			return
		}
		var ups []tgUpdate
		if err := t.call(token, "getUpdates", url.Values{"timeout": {"20"}, "offset": {strconv.FormatInt(offset, 10)}}, &ups); err != nil {
			time.Sleep(3 * time.Second)
			continue
		}
		for _, u := range ups {
			offset = u.UpdateID + 1
			if u.Message == nil || strings.TrimSpace(u.Message.Text) != "/start "+code {
				continue
			}
			chat := strconv.FormatInt(u.Message.Chat.ID, 10)
			from := u.Message.From
			uid := strconv.FormatInt(from.ID, 10)
			t.store.Update(func(c *Config) error {
				c.Alerts.TelegramChat = chat
				c.Alerts.TelegramCommands = true
				for _, x := range c.Alerts.TelegramUsers {
					if x.ID == uid {
						return nil
					}
				}
				c.Alerts.TelegramUsers = append(c.Alerts.TelegramUsers, TGUser{ID: uid, Name: tgName(from.FirstName, from.LastName, from.Username)})
				return nil
			})
			// acknowledge the processed updates so the command poller does not see /start again
			t.call(token, "getUpdates", url.Values{"timeout": {"0"}, "offset": {strconv.FormatInt(offset, 10)}}, nil)
			t.connMu.Lock()
			t.conn.Active, t.conn.Done, t.conn.Chat = false, true, chat
			t.connMu.Unlock()
			t.Send("✅ <b>Connected!</b>\nYou will get PirateTunnel alerts here.\n\nCommands: /status · /ip · /speedtest")
			return
		}
	}
}

// notAllowed records the attempt and tells the user (once) their ID.
func (t *Telegram) notAllowed(token string, uid int64, chat, name, text string) {
	t.connMu.Lock()
	id := strconv.FormatInt(uid, 10)
	found := false
	for i := range t.pending {
		if t.pending[i].ID == id {
			t.pending[i].Time, t.pending[i].Text, t.pending[i].Name, found = time.Now().Unix(), text, name, true
		}
	}
	if !found {
		t.pending = append(t.pending, TGPending{ID: id, Name: name, Text: text, Time: time.Now().Unix()})
		if len(t.pending) > 20 {
			t.pending = t.pending[len(t.pending)-20:]
		}
	}
	if t.warned == nil {
		t.warned = map[int64]bool{}
	}
	first := !t.warned[uid]
	t.warned[uid] = true
	t.connMu.Unlock()
	if first && chat == id { // only answer in private chats
		t.SendTo(token, chat, "⛔ You are not allowed to use this bot.\nYour Telegram user ID is <code>"+id+"</code>. Ask the owner to add it in the panel.")
	}
}

// migrateUsers: setups from before the allowlist keep the connected private chat as allowed user.
func (t *Telegram) migrateUsers(a Alerts) {
	if len(a.TelegramUsers) > 0 || a.TelegramChat == "" || strings.HasPrefix(a.TelegramChat, "-") {
		return
	}
	t.store.Update(func(c *Config) error {
		if len(c.Alerts.TelegramUsers) == 0 {
			c.Alerts.TelegramUsers = []TGUser{{ID: c.Alerts.TelegramChat, Name: "owner (connected)"}}
		}
		return nil
	})
}

func batteryText(b BatteryInfo) string {
	var sb strings.Builder
	sb.WriteString("<b>Battery</b>")
	if b.Rating != "" {
		sb.WriteString(" · " + b.Rating)
	}
	sb.WriteString(fmt.Sprintf("\n🔋 %d%% · %s", b.Level, b.Status))
	if b.Plugged != "" {
		sb.WriteString(" · 🔌 " + b.Plugged)
	}
	if b.CapacityPct > 0 {
		sb.WriteString(fmt.Sprintf("\n💪 Capacity %.0f%% (%d of %d mAh)", b.CapacityPct, b.FullMAh, b.DesignMAh))
	}
	if b.VendorPct > 0 {
		sb.WriteString(fmt.Sprintf("\n🩺 Health index %d%%", b.VendorPct))
	}
	if b.Cycles > 0 {
		sb.WriteString(fmt.Sprintf("\n🔁 %d charge cycles", b.Cycles))
	}
	if b.AgeDays > 0 {
		sb.WriteString(fmt.Sprintf("\n📅 In use for %d days", b.AgeDays))
	}
	sb.WriteString(fmt.Sprintf("\n🌡 %.1f°C", b.TempC))
	if b.VoltageV > 0 {
		sb.WriteString(fmt.Sprintf(" · %.2f V", b.VoltageV))
	}
	if b.CurrentMA != 0 {
		sb.WriteString(fmt.Sprintf(" · %+d mA", b.CurrentMA))
	}
	if b.RuntimeH > 0 {
		sb.WriteString(fmt.Sprintf("\n⏳ About %.0f h on battery at this drain", b.RuntimeH))
	}
	if b.Advice != "" {
		sb.WriteString("\n" + b.Advice)
	}
	return sb.String()
}

// tgCommands is the single list behind /help and the menu Telegram shows when you type "/".
var tgCommands = [][2]string{
	{"status", "Phone and proxy status"},
	{"battery", "Battery health report"},
	{"ip", "Current public IP"},
	{"speedtest", "Run a speed test (about 20 s)"},
	{"report", "Report since the last daily/weekly report"},
	{"users", "Proxy users: list, edit, limits, delete"},
	{"adduser", "Add a proxy user: /adduser name [password]"},
	{"set", "Change a user: /set name quota|speed|conns|days|password|note value"},
	{"deluser", "Delete a proxy user: /deluser name"},
	{"restart", "Restart the proxies (asks first)"},
	{"wifi", "Reconnect Wi-Fi (asks first)"},
	{"reboot", "Reboot the phone (asks first)"},
	{"help", "List all commands"},
}

// syncCommands publishes the command menu only to allowed users (per-chat scope),
// so strangers who find the bot see no menu. It re-runs when the token, the
// allowlist or the commands switch changes.
func (t *Telegram) syncCommands(a Alerts) {
	ids := []string{}
	if a.TelegramToken != "" && a.TelegramCommands {
		for _, u := range a.TelegramUsers {
			ids = append(ids, u.ID)
		}
	}
	sort.Strings(ids)
	sig := a.TelegramToken + "|" + strings.Join(ids, ",")
	t.cmdMu.Lock()
	defer t.cmdMu.Unlock()
	if sig == t.cmdSig || a.TelegramToken == "" {
		return
	}
	list := make([]map[string]string, 0, len(tgCommands))
	for _, c := range tgCommands {
		list = append(list, map[string]string{"command": c[0], "description": c[1]})
	}
	cmds, _ := json.Marshal(list)
	scope := func(id string) string { return `{"type":"chat","chat_id":` + id + `}` }
	ok := t.call(a.TelegramToken, "deleteMyCommands", url.Values{}, nil) == nil // no menu for everyone else
	keep := map[string]bool{}
	for _, id := range ids {
		keep[id] = true
		// a user who never opened the bot gives "chat not found"; that is not worth retrying
		_ = t.call(a.TelegramToken, "setMyCommands", url.Values{"commands": {string(cmds)}, "scope": {scope(id)}}, nil)
	}
	for _, id := range t.cmdIDs {
		if !keep[id] {
			_ = t.call(a.TelegramToken, "deleteMyCommands", url.Values{"scope": {scope(id)}}, nil)
		}
	}
	if ok {
		t.cmdSig, t.cmdIDs = sig, ids
	}
}

func htmlEsc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

type tgAsk struct {
	action  string
	chat    string
	expires time.Time
}

var tgActions = map[string]struct{ question, button, done string }{
	"/restart": {"Restart all proxies? Active connections will drop for a moment.", "🔄 Restart proxies", "🔄 Proxies restarted."},
	"/wifi":    {"Reconnect Wi-Fi? The phone is offline for about 10 seconds.", "📶 Reconnect Wi-Fi", "📶 Wi-Fi is reconnecting. Back in about 10 seconds."},
	"/reboot":  {"Reboot the phone? It is offline for 1-2 minutes.", "♻️ Reboot phone", "♻️ Rebooting. You get a message when it is back."},
}

// ask sends a question with a confirm and a cancel button.
func (t *Telegram) ask(token, chat, action string) {
	if !isRoot && action != "/restart" {
		t.SendTo(token, chat, "This needs root, which this phone does not have.")
		return
	}
	act := tgActions[action]
	code := newID()
	t.askMu.Lock()
	if t.asks == nil {
		t.asks = map[string]tgAsk{}
	}
	for k, v := range t.asks {
		if time.Now().After(v.expires) {
			delete(t.asks, k)
		}
	}
	t.asks[code] = tgAsk{action: action, chat: chat, expires: time.Now().Add(2 * time.Minute)}
	t.askMu.Unlock()
	kb, _ := json.Marshal(map[string]any{"inline_keyboard": [][]map[string]string{{
		{"text": act.button, "callback_data": "ok:" + code},
		{"text": "Cancel", "callback_data": "no:" + code},
	}}})
	t.call(token, "sendMessage", url.Values{"chat_id": {chat}, "text": {"❓ " + act.question + "\n(Button works for 2 minutes.)"}, "reply_markup": {string(kb)}}, nil)
}

func (t *Telegram) onButton(token string, allowed bool, cbID, data string, msg *struct {
	MessageID int64 `json:"message_id"`
	Chat      struct {
		ID int64 `json:"id"`
	} `json:"chat"`
}) {
	if strings.HasPrefix(data, "u:") && msg != nil {
		if !allowed {
			t.call(token, "answerCallbackQuery", url.Values{"callback_query_id": {cbID}, "text": {"Not allowed"}}, nil)
			return
		}
		t.userButton(token, cbID, data, msg.Chat.ID, msg.MessageID)
		return
	}
	answer := func(txt string) {
		t.call(token, "answerCallbackQuery", url.Values{"callback_query_id": {cbID}, "text": {txt}}, nil)
	}
	if !allowed {
		answer("Not allowed")
		return
	}
	op, code, _ := strings.Cut(data, ":")
	t.askMu.Lock()
	ask, ok := t.asks[code]
	delete(t.asks, code)
	t.askMu.Unlock()
	edit := func(txt string) {
		if msg != nil {
			t.call(token, "editMessageText", url.Values{"chat_id": {strconv.FormatInt(msg.Chat.ID, 10)},
				"message_id": {strconv.FormatInt(msg.MessageID, 10)}, "text": {txt}}, nil)
		}
	}
	switch {
	case !ok || time.Now().After(ask.expires) || msg == nil || strconv.FormatInt(msg.Chat.ID, 10) != ask.chat:
		answer("This button has expired")
		edit("⌛ Expired. Send the command again.")
		return
	case op != "ok":
		answer("Cancelled")
		edit("Cancelled.")
		return
	}
	answer("OK")
	edit(tgActions[ask.action].done)
	log.Printf("telegram: %s confirmed", ask.action)
	switch ask.action {
	case "/restart":
		t.mgr.RestartAll()
	case "/wifi":
		go reconnectWifi()
	case "/reboot":
		time.Sleep(2 * time.Second) // let the edit reach Telegram first
		go rebootPhone()
	}
}
