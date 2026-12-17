package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Proxy user management from Telegram: /users opens a menu with buttons,
// /adduser, /deluser and /set work as text commands.
// Button data: "u:<userID>:<action>[:<value>]" (Telegram allows 64 bytes).

type tgButton struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

func (t *Telegram) findUser(key string) (User, bool) {
	for _, u := range t.store.Get().Users {
		if u.ID == key || strings.EqualFold(u.Username, key) {
			return u, true
		}
	}
	return User{}, false
}

// changeUser edits one user, saves, and applies the new config to the proxies.
func (t *Telegram) changeUser(id string, fn func(u *User) error) (User, error) {
	var out User
	c, err := t.store.Update(func(c *Config) error {
		for i := range c.Users {
			if c.Users[i].ID == id {
				if err := fn(&c.Users[i]); err != nil {
					return err
				}
				out = c.Users[i]
				return nil
			}
		}
		return errors.New("user not found")
	})
	if err == nil {
		t.mgr.Apply(c)
	}
	return out, err
}

func (t *Telegram) deleteUser(id string) error {
	c, err := t.store.Update(func(c *Config) error {
		found := false
		out := c.Users[:0]
		for _, u := range c.Users {
			if u.ID == id {
				found = true
				continue
			}
			out = append(out, u)
		}
		if !found {
			return errors.New("user not found")
		}
		c.Users = out
		for i := range c.Listeners {
			l := &c.Listeners[i]
			keep := l.Users[:0]
			for _, uid := range l.Users {
				if uid != id {
					keep = append(keep, uid)
				}
			}
			l.Users = keep
		}
		return nil
	})
	if err == nil {
		t.mgr.Apply(c)
	}
	return err
}

func (t *Telegram) addUser(name, pw string) (User, error) {
	if pw == "" {
		pw = randomPassword(14)
	}
	u := User{ID: newID(), Username: name, Password: pw, Enabled: true, Created: time.Now().Unix()}
	c, err := t.store.Update(func(c *Config) error { c.Users = append(c.Users, u); return nil })
	if err == nil {
		t.mgr.Apply(c)
	}
	return u, err
}

func (t *Telegram) proxyURLs(u User) []string {
	ip := t.mon.Current().PublicIP
	if ip == "" {
		ip = "PUBLIC-IP"
	}
	var out []string
	for _, l := range t.store.Get().Listeners {
		allowed := len(l.Users) == 0
		for _, id := range l.Users {
			if id == u.ID {
				allowed = true
			}
		}
		if !l.Enabled || !allowed {
			continue
		}
		scheme := "http"
		if l.Type == "socks5" {
			scheme = "socks5h"
		}
		pu := url.URL{Scheme: scheme, User: url.UserPassword(u.Username, u.Password), Host: net.JoinHostPort(ip, strconv.Itoa(l.Port))}
		out = append(out, pu.String())
	}
	return out
}

func fmtLimitGB(g float64) string {
	if g <= 0 {
		return "unlimited"
	}
	return strconv.FormatFloat(g, 'f', -1, 64) + " GB"
}

func (t *Telegram) userLine(u User) string {
	st := t.mgr.Stats.user(u.Username)
	icon := "✅"
	if !u.Enabled {
		icon = "⛔"
	}
	if u.Expires > 0 && time.Now().Unix() >= u.Expires {
		icon = "⌛"
	}
	line := fmt.Sprintf("%s <b>%s</b> · %s", icon, htmlEsc(u.Username), fmtBytes(st.Month.Load()))
	if u.QuotaGB > 0 {
		line += " / " + fmtLimitGB(u.QuotaGB)
	}
	if n := st.Conns.Load(); n > 0 {
		line += fmt.Sprintf(" · %d active", n)
	}
	return line
}

func (t *Telegram) userDetail(u User) string {
	st := t.mgr.Stats.user(u.Username)
	var sb strings.Builder
	sb.WriteString(t.userLine(u))
	if u.Note != "" {
		sb.WriteString("\n📝 " + htmlEsc(u.Note))
	}
	fmt.Fprintf(&sb, "\n📦 Data per month: %s (used %s)", fmtLimitGB(u.QuotaGB), fmtBytes(st.Month.Load()))
	speed := "unlimited"
	if u.MaxMbps > 0 {
		speed = strconv.FormatFloat(u.MaxMbps, 'f', -1, 64) + " Mbit/s"
	}
	conns := "unlimited"
	if u.MaxConns > 0 {
		conns = strconv.Itoa(u.MaxConns)
	}
	exp := "never"
	if u.Expires > 0 {
		exp = time.Unix(u.Expires, 0).Format("Mon 2 Jan 2006")
		if time.Now().Unix() >= u.Expires {
			exp += " (expired)"
		}
	}
	fmt.Fprintf(&sb, "\n⚡ Max speed: %s\n🔗 Max connections: %s\n📅 Expires: %s", speed, conns, exp)
	if ls := st.LastSeen.Load(); ls > 0 {
		ip, _ := st.LastIP.Load().(string)
		fmt.Fprintf(&sb, "\n👀 Last seen %s from %s", time.Unix(ls, 0).Format("Mon 2 Jan 15:04"), htmlEsc(ip))
	}
	for _, x := range t.proxyURLs(u) {
		sb.WriteString("\n<code>" + htmlEsc(x) + "</code>")
	}
	return sb.String()
}

func (t *Telegram) usersList() (string, [][]tgButton) {
	users := t.store.Get().Users
	var sb strings.Builder
	fmt.Fprintf(&sb, "👥 <b>Proxy users</b> (%d)", len(users))
	var kb [][]tgButton
	var row []tgButton
	for _, u := range users {
		sb.WriteString("\n" + t.userLine(u))
		row = append(row, tgButton{"👤 " + u.Username, "u:" + u.ID + ":menu"})
		if len(row) == 2 {
			kb, row = append(kb, row), nil
		}
	}
	if len(row) > 0 {
		kb = append(kb, row)
	}
	if len(users) == 0 {
		sb.WriteString("\nNo users yet.")
	}
	sb.WriteString("\n\nTap a user to change it. New user: <code>/adduser name</code> (password optional).")
	return sb.String(), kb
}

func (t *Telegram) userMenu(u User) (string, [][]tgButton) {
	p := "u:" + u.ID + ":"
	toggle := tgButton{"⛔ Disable", p + "off"}
	if !u.Enabled {
		toggle = tgButton{"✅ Enable", p + "on"}
	}
	return t.userDetail(u), [][]tgButton{
		{toggle, {"🔑 New password", p + "pw"}},
		{{"📦 Data limit", p + "q"}, {"⚡ Speed", p + "s"}},
		{{"🔗 Connections", p + "c"}, {"📅 Expiry", p + "e"}},
		{{"♻️ Reset month", p + "reset"}, {"🗑 Delete", p + "del"}},
		{{"⬅️ All users", "u:-:list"}},
	}
}

func choices(p, key string, opts [][2]string) [][]tgButton {
	var kb [][]tgButton
	var row []tgButton
	for _, o := range opts {
		row = append(row, tgButton{o[0], p + key + ":" + o[1]})
		if len(row) == 3 {
			kb, row = append(kb, row), nil
		}
	}
	if len(row) > 0 {
		kb = append(kb, row)
	}
	return append(kb, []tgButton{{"⬅️ Back", p + "menu"}})
}

// sendMenu sends (msgID == 0) or edits a message with buttons.
func (t *Telegram) sendMenu(token string, chat, msgID int64, text string, kb [][]tgButton) {
	v := url.Values{"chat_id": {strconv.FormatInt(chat, 10)}, "text": {text}, "parse_mode": {"HTML"}, "disable_web_page_preview": {"true"}}
	if kb != nil {
		b, _ := json.Marshal(map[string]any{"inline_keyboard": kb})
		v.Set("reply_markup", string(b))
	}
	method := "sendMessage"
	if msgID != 0 {
		method = "editMessageText"
		v.Set("message_id", strconv.FormatInt(msgID, 10))
	}
	if err := t.call(token, method, v, nil); err != nil && !strings.Contains(err.Error(), "not modified") {
		log.Printf("telegram menu: %v", err)
	}
}

func (t *Telegram) userCommand(token, chat, cmd, args string) {
	chatID, _ := strconv.ParseInt(chat, 10, 64)
	reply := func(txt string) { t.SendTo(token, chat, txt) }
	f := strings.Fields(args)
	switch cmd {
	case "/users":
		txt, kb := t.usersList()
		t.sendMenu(token, chatID, 0, txt, kb)
	case "/user":
		if len(f) < 1 {
			reply("Usage: <code>/user name</code>")
			return
		}
		u, ok := t.findUser(f[0])
		if !ok {
			reply("No user called " + htmlEsc(f[0]) + ". See /users")
			return
		}
		txt, kb := t.userMenu(u)
		t.sendMenu(token, chatID, 0, txt, kb)
	case "/adduser":
		if len(f) < 1 || len(f) > 2 {
			reply("Usage: <code>/adduser name [password]</code>\nWithout a password a strong one is generated.")
			return
		}
		pw := ""
		if len(f) == 2 {
			pw = f[1]
		}
		u, err := t.addUser(f[0], pw)
		if err != nil {
			reply("❌ " + htmlEsc(err.Error()))
			return
		}
		log.Printf("telegram: user %s added", u.Username)
		txt, kb := t.userMenu(u)
		t.sendMenu(token, chatID, 0, "➕ User added.\n"+txt, kb)
	case "/deluser":
		if len(f) != 1 {
			reply("Usage: <code>/deluser name</code>")
			return
		}
		u, ok := t.findUser(f[0])
		if !ok {
			reply("No user called " + htmlEsc(f[0]))
			return
		}
		t.sendMenu(token, chatID, 0, "🗑 Delete <b>"+htmlEsc(u.Username)+"</b>? Their proxy access stops right away.",
			[][]tgButton{{{"🗑 Yes, delete", "u:" + u.ID + ":delok"}, {"Cancel", "u:" + u.ID + ":menu"}}})
	case "/set":
		if len(f) < 3 {
			reply("Usage: <code>/set name field value</code>\nFields: <code>quota</code> (GB, 0 = unlimited), <code>speed</code> (Mbit/s), <code>conns</code>, <code>days</code> (expires in N days, 0 = never), <code>password</code>, <code>note</code>, <code>enabled</code> (on/off)\nExample: <code>/set alice quota 50</code>")
			return
		}
		u, ok := t.findUser(f[0])
		if !ok {
			reply("No user called " + htmlEsc(f[0]))
			return
		}
		val := strings.Join(f[2:], " ")
		num, numErr := strconv.ParseFloat(strings.ReplaceAll(val, ",", "."), 64)
		needNum := func() error {
			if numErr != nil || num < 0 {
				return errors.New("value must be a number of 0 or more")
			}
			return nil
		}
		u, err := t.changeUser(u.ID, func(x *User) error {
			switch strings.ToLower(f[1]) {
			case "quota", "data", "gb":
				if err := needNum(); err != nil {
					return err
				}
				x.QuotaGB = num
			case "speed", "mbps":
				if err := needNum(); err != nil {
					return err
				}
				x.MaxMbps = num
			case "conns", "connections":
				if err := needNum(); err != nil {
					return err
				}
				x.MaxConns = int(num)
			case "days", "expires":
				if err := needNum(); err != nil {
					return err
				}
				x.Expires = expiryIn(int(num))
			case "password", "pw":
				x.Password = val
			case "note":
				x.Note = val
			case "enabled":
				x.Enabled = val == "on" || val == "1" || val == "yes" || val == "true"
			default:
				return errors.New("unknown field " + f[1])
			}
			return nil
		})
		if err != nil {
			reply("❌ " + htmlEsc(err.Error()))
			return
		}
		log.Printf("telegram: user %s changed (%s)", u.Username, f[1])
		txt, kb := t.userMenu(u)
		t.sendMenu(token, chatID, 0, "✏️ Saved.\n"+txt, kb)
	}
}

// expiryIn returns the end of the day N days from now (0 = never).
func expiryIn(days int) int64 {
	if days <= 0 {
		return 0
	}
	d := time.Now().AddDate(0, 0, days)
	return time.Date(d.Year(), d.Month(), d.Day(), 23, 59, 59, 0, d.Location()).Unix()
}

func (t *Telegram) userButton(token, cbID, data string, chat, msgID int64) {
	answer := func(txt string) {
		t.call(token, "answerCallbackQuery", url.Values{"callback_query_id": {cbID}, "text": {txt}}, nil)
	}
	parts := strings.SplitN(data, ":", 4) // u, id, action, value
	if len(parts) < 3 {
		answer("?")
		return
	}
	id, action, val := parts[1], parts[2], ""
	if len(parts) == 4 {
		val = parts[3]
	}
	if action == "list" {
		answer("")
		txt, kb := t.usersList()
		t.sendMenu(token, chat, msgID, txt, kb)
		return
	}
	u, ok := t.findUser(id)
	if !ok {
		answer("User not found")
		txt, kb := t.usersList()
		t.sendMenu(token, chat, msgID, txt, kb)
		return
	}
	p := "u:" + u.ID + ":"
	show := func(prefix string, u User) {
		txt, kb := t.userMenu(u)
		t.sendMenu(token, chat, msgID, prefix+txt, kb)
	}
	change := func(msg string, fn func(x *User)) {
		nu, err := t.changeUser(u.ID, func(x *User) error { fn(x); return nil })
		if err != nil {
			answer("Failed: " + err.Error())
			return
		}
		log.Printf("telegram: user %s: %s", nu.Username, msg)
		answer(msg)
		show("✏️ "+msg+"\n", nu)
	}
	num, _ := strconv.ParseFloat(val, 64)
	switch action {
	case "menu":
		answer("")
		show("", u)
	case "on":
		change("Enabled", func(x *User) { x.Enabled = true })
	case "off":
		change("Disabled", func(x *User) { x.Enabled = false })
	case "pw":
		pw := randomPassword(14)
		change("New password set", func(x *User) { x.Password = pw })
	case "reset":
		t.mgr.ResetUsage(u.Username)
		answer("Counter reset")
		show("♻️ This month's counter is back at 0.\n", u)
	case "del":
		answer("")
		t.sendMenu(token, chat, msgID, "🗑 Delete <b>"+htmlEsc(u.Username)+"</b>? Their proxy access stops right away.",
			[][]tgButton{{{"🗑 Yes, delete", p + "delok"}, {"Cancel", p + "menu"}}})
	case "delok":
		if err := t.deleteUser(u.ID); err != nil {
			answer("Failed: " + err.Error())
			return
		}
		log.Printf("telegram: user %s deleted", u.Username)
		answer("Deleted")
		txt, kb := t.usersList()
		t.sendMenu(token, chat, msgID, "🗑 "+htmlEsc(u.Username)+" deleted.\n\n"+txt, kb)
	case "q":
		if val == "" {
			answer("")
			t.sendMenu(token, chat, msgID, "📦 Data per month for <b>"+htmlEsc(u.Username)+"</b> (now "+fmtLimitGB(u.QuotaGB)+").\nOther value: <code>/set "+htmlEsc(u.Username)+" quota 75</code>",
				choices(p, "q", [][2]string{{"10 GB", "10"}, {"50 GB", "50"}, {"100 GB", "100"}, {"250 GB", "250"}, {"500 GB", "500"}, {"Unlimited", "0"}}))
			return
		}
		change("Data limit: "+fmtLimitGB(num), func(x *User) { x.QuotaGB = num })
	case "s":
		if val == "" {
			answer("")
			t.sendMenu(token, chat, msgID, "⚡ Max speed for <b>"+htmlEsc(u.Username)+"</b>.\nOther value: <code>/set "+htmlEsc(u.Username)+" speed 30</code>",
				choices(p, "s", [][2]string{{"5 Mbit/s", "5"}, {"10 Mbit/s", "10"}, {"25 Mbit/s", "25"}, {"50 Mbit/s", "50"}, {"100 Mbit/s", "100"}, {"Unlimited", "0"}}))
			return
		}
		label := "unlimited"
		if num > 0 {
			label = val + " Mbit/s"
		}
		change("Max speed: "+label, func(x *User) { x.MaxMbps = num })
	case "c":
		if val == "" {
			answer("")
			t.sendMenu(token, chat, msgID, "🔗 Max connections at once for <b>"+htmlEsc(u.Username)+"</b>.\nOther value: <code>/set "+htmlEsc(u.Username)+" conns 20</code>",
				choices(p, "c", [][2]string{{"1", "1"}, {"3", "3"}, {"5", "5"}, {"10", "10"}, {"50", "50"}, {"Unlimited", "0"}}))
			return
		}
		label := "unlimited"
		if num > 0 {
			label = val
		}
		change("Max connections: "+label, func(x *User) { x.MaxConns = int(num) })
	case "e":
		if val == "" {
			answer("")
			t.sendMenu(token, chat, msgID, "📅 Expiry for <b>"+htmlEsc(u.Username)+"</b> (counted from today).\nOther value: <code>/set "+htmlEsc(u.Username)+" days 14</code>",
				choices(p, "e", [][2]string{{"1 day", "1"}, {"7 days", "7"}, {"30 days", "30"}, {"90 days", "90"}, {"1 year", "365"}, {"Never", "0"}}))
			return
		}
		exp := expiryIn(int(num))
		label := "never expires"
		if exp > 0 {
			label = "expires " + time.Unix(exp, 0).Format("2 Jan 2006")
		}
		change("Now "+label, func(x *User) { x.Expires = exp })
	default:
		answer("?")
	}
}
