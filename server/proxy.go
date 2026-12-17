package main

import (
	"bufio"
	"context"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ---------- DNS / dialing ----------

type DNS struct {
	mu      sync.RWMutex
	servers []string // host:port, best first
	cur     atomic.Int32
}

func (d *DNS) Set(servers []string) {
	d.mu.Lock()
	changed := strings.Join(servers, ",") != strings.Join(d.servers, ",")
	d.servers = servers
	d.mu.Unlock()
	if changed {
		d.cur.Store(0)
	}
}

func (d *DNS) Servers() []string {
	d.mu.RLock()
	defer d.mu.RUnlock()
	return append([]string(nil), d.servers...)
}

// Resolver uses the current server; a server that does not answer is skipped
// (the resolver retries and then gets the next one).
func (d *DNS) Resolver() *net.Resolver {
	return &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			srv := d.Servers()
			if len(srv) == 0 {
				return nil, errors.New("no DNS servers")
			}
			i := int(d.cur.Load()) % len(srv)
			c, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, network, srv[i])
			if err != nil {
				d.cur.CompareAndSwap(int32(i), int32((i+1)%len(srv)))
				return nil, err
			}
			fail := func() { d.cur.CompareAndSwap(int32(i), int32((i+1)%len(srv))) }
			if u, ok := c.(*net.UDPConn); ok {
				// keep the PacketConn interface: Go's resolver uses it to pick UDP framing
				return &dnsUDPConn{UDPConn: u, fail: fail}, nil
			}
			return &dnsConn{Conn: c, fail: fail}, nil
		},
	}
}

type dnsUDPConn struct {
	*net.UDPConn
	fail func()
}

func (c *dnsUDPConn) Read(b []byte) (int, error) {
	n, err := c.UDPConn.Read(b)
	if err != nil && n == 0 && dnsDead(err) {
		c.fail()
	}
	return n, err
}

func dnsDead(err error) bool {
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		return true
	}
	return errors.Is(err, syscall.ECONNREFUSED)
}

type dnsConn struct {
	net.Conn
	fail func()
}

func (c *dnsConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if err != nil && n == 0 && dnsDead(err) {
		c.fail()
	}
	return n, err
}

// ---------- stats ----------

type UserStat struct {
	BytesUp   atomic.Int64
	BytesDown atomic.Int64
	Conns     atomic.Int64 // active
	Total     atomic.Int64
	LastSeen  atomic.Int64
	LastIP    atomic.Value // string
	Month     atomic.Int64 // bytes this calendar month (persisted in usage.json)
	quota     atomic.Int64 // bytes per month, 0 = unlimited
	capped    atomic.Bool  // speed cap active
	limUp     rateLimiter
	limDown   rateLimiter
}

type Stats struct {
	mu    sync.Mutex
	users map[string]*UserStat // by username
	Up    atomic.Int64
	Down  atomic.Int64
	Act   atomic.Int64
}

func (s *Stats) user(name string) *UserStat {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.users == nil {
		s.users = map[string]*UserStat{}
	}
	u := s.users[name]
	if u == nil {
		u = &UserStat{}
		s.users[name] = u
	}
	return u
}

type UserStatView struct {
	Username  string `json:"username"`
	BytesUp   int64  `json:"bytes_up"`
	BytesDown int64  `json:"bytes_down"`
	Active    int64  `json:"active"`
	Total     int64  `json:"total"`
	LastSeen  int64  `json:"last_seen"`
	LastIP    string `json:"last_ip"`
	Month     int64  `json:"month_bytes"`
}

func (s *Stats) Snapshot() []UserStatView {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []UserStatView{}
	for n, u := range s.users {
		ip, _ := u.LastIP.Load().(string)
		out = append(out, UserStatView{n, u.BytesUp.Load(), u.BytesDown.Load(), u.Conns.Load(), u.Total.Load(), u.LastSeen.Load(), ip, u.Month.Load()})
	}
	return out
}

// ---------- manager ----------

type running struct {
	cfg    atomic.Pointer[Listener]
	ln     net.Listener
	active atomic.Int64
	total  atomic.Int64
	conns  sync.Map // net.Conn -> struct{}
}

type ListenerState struct {
	ID      string `json:"id"`
	Running bool   `json:"running"`
	Error   string `json:"error"`
	Active  int64  `json:"active"`
	Total   int64  `json:"total"`
}

type Manager struct {
	mu        sync.Mutex
	run       map[string]*running
	errs      map[string]string
	store     *Store
	dns       *DNS
	dialer    *net.Dialer
	Stats     Stats
	OnError   func(name, err string)
	usage     *Usage
	self      UserStat // traffic of the internal self-check, kept out of the user stats
	selfPw    string
	checks    sync.Map // listener id -> CheckState
	onBattery func() bool
}

func NewManager(store *Store, dns *DNS) *Manager {
	return &Manager{
		run: map[string]*running{}, errs: map[string]string{}, store: store, dns: dns, selfPw: randomPassword(24),
		dialer: &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second, Resolver: dns.Resolver()},
	}
}

// Apply reconciles running listeners with config. Listeners whose port/type
// did not change keep running (active connections are not dropped).
func (m *Manager) Apply(c Config) {
	m.applyLimits(c)
	m.mu.Lock()
	defer m.mu.Unlock()
	want := map[string]Listener{}
	for _, l := range c.Listeners {
		if l.Enabled {
			want[l.ID] = l
		}
	}
	for id, r := range m.run {
		l, ok := want[id]
		cur := r.cfg.Load()
		if !ok || l.Port != cur.Port || l.Type != cur.Type {
			m.stopLocked(id, r)
		}
	}
	for id := range m.errs {
		if _, ok := want[id]; !ok {
			delete(m.errs, id)
		}
	}
	for id, l := range want {
		l := l
		if r, ok := m.run[id]; ok {
			r.cfg.Store(&l)
			continue
		}
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", l.Port))
		if err != nil {
			m.errs[id] = err.Error()
			log.Printf("listener %s: %v", l.Name, err)
			if m.OnError != nil {
				go m.OnError(l.Name, err.Error())
			}
			continue
		}
		delete(m.errs, id)
		r := &running{ln: ln}
		r.cfg.Store(&l)
		m.run[id] = r
		go m.serve(r)
		log.Printf("listener %s (%s) on :%d", l.Name, l.Type, l.Port)
	}
}

func (m *Manager) stopLocked(id string, r *running) {
	r.ln.Close()
	r.conns.Range(func(k, _ any) bool { k.(net.Conn).Close(); return true })
	delete(m.run, id)
}

// RestartAll closes every listener and connection, then re-applies config.
// RestartOne restarts a single listener (used by the self-check).
func (m *Manager) RestartOne(id string) {
	m.mu.Lock()
	if r, ok := m.run[id]; ok {
		m.stopLocked(id, r)
	}
	m.mu.Unlock()
	m.Apply(m.store.Get())
}

func (m *Manager) RestartAll() {
	m.mu.Lock()
	for id, r := range m.run {
		m.stopLocked(id, r)
	}
	m.mu.Unlock()
	m.Apply(m.store.Get())
}

func (m *Manager) States() []ListenerState {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []ListenerState{}
	for id, r := range m.run {
		out = append(out, ListenerState{ID: id, Running: true, Active: r.active.Load(), Total: r.total.Load()})
	}
	for id, e := range m.errs {
		out = append(out, ListenerState{ID: id, Error: e})
	}
	return out
}

func (m *Manager) serve(r *running) {
	for {
		c, err := r.ln.Accept()
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			return
		}
		go m.handle(r, c)
	}
}

func clientIP(c net.Conn) net.IP {
	if a, ok := c.RemoteAddr().(*net.TCPAddr); ok {
		return a.IP
	}
	return nil
}

func ipAllowed(l *Listener, ip net.IP) bool {
	if len(l.AllowIPs) == 0 {
		return true
	}
	for _, s := range l.AllowIPs {
		if n, err := parseIPOrCIDR(s); err == nil && n.Contains(ip) {
			return true
		}
	}
	return false
}

// selfCheckUser is the internal account the panel uses to test its own
// proxies; it only works from the phone itself (loopback).
const selfCheckUser = "__piratetunnel_selfcheck"

// auth validates credentials for listener l. It returns the user's stats and,
// when the password is right but a limit blocks the user, the reason.
func (m *Manager) auth(l *Listener, c net.Conn, user, pass string) (*UserStat, string, bool) {
	if user == selfCheckUser {
		ip := clientIP(c)
		if ip != nil && ip.IsLoopback() && subtle.ConstantTimeCompare([]byte(pass), []byte(m.selfPw)) == 1 {
			return &m.self, "", true
		}
		return nil, "", false
	}
	cfg := m.store.Get()
	for _, u := range cfg.Users {
		if !u.Enabled || u.Username != user {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(u.Password), []byte(pass)) != 1 {
			return nil, "", false
		}
		allowed := len(l.Users) == 0
		for _, id := range l.Users {
			if id == u.ID {
				allowed = true
			}
		}
		if !allowed {
			return nil, "", false
		}
		us := m.Stats.user(user)
		if why := m.checkLimits(u, us); why != "" {
			return nil, why, false
		}
		m.touch(us, c)
		return us, "", true
	}
	return nil, "", false
}

func (m *Manager) handle(r *running, c net.Conn) {
	r.conns.Store(c, struct{}{})
	r.active.Add(1)
	r.total.Add(1)
	defer func() {
		c.Close()
		r.conns.Delete(c)
		r.active.Add(-1)
	}()
	l := r.cfg.Load()
	if !ipAllowed(l, clientIP(c)) {
		return
	}
	c.SetDeadline(time.Now().Add(30 * time.Second))
	if l.Type == "socks5" {
		m.handleSocks(l, c)
	} else {
		m.handleHTTP(l, c)
	}
}

// pipe copies both ways and accounts bytes; returns when either side closes.
func (m *Manager) pipe(client io.ReadWriter, cc net.Conn, up net.Conn, us *UserStat) {
	m.Stats.Act.Add(1)
	us.Conns.Add(1)
	defer func() { m.Stats.Act.Add(-1); us.Conns.Add(-1) }()
	done := make(chan struct{}, 2)
	go func() {
		copyCount(up, client, &m.Stats.Up, us, true)
		if tc, ok := up.(*net.TCPConn); ok {
			tc.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		copyCount(cc, up, &m.Stats.Down, us, false)
		if tc, ok := cc.(*net.TCPConn); ok {
			tc.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
	// give the other direction a moment to flush, then tear down
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	up.Close()
	cc.Close()
}

var bufPool = sync.Pool{New: func() any { b := make([]byte, 32*1024); return &b }}

func copyCount(dst io.Writer, src io.Reader, global *atomic.Int64, us *UserStat, upload bool) (int64, error) {
	bp := bufPool.Get().(*[]byte)
	defer bufPool.Put(bp)
	buf := *bp
	ctr, lim := &us.BytesDown, &us.limDown
	if upload {
		ctr, lim = &us.BytesUp, &us.limUp
	}
	var total int64
	for {
		n, err := src.Read(buf)
		if n > 0 {
			w, werr := dst.Write(buf[:n])
			total += int64(w)
			global.Add(int64(w))
			ctr.Add(int64(w))
			month := us.Month.Add(int64(w))
			if werr != nil {
				return total, werr
			}
			if us.capped.Load() {
				lim.wait(w)
			}
			if q := us.quota.Load(); q > 0 && month >= q {
				return total, errQuota
			}
		}
		if err != nil {
			return total, err
		}
	}
}

func (m *Manager) touch(us *UserStat, c net.Conn) {
	us.Total.Add(1)
	us.LastSeen.Store(time.Now().Unix())
	if ip := clientIP(c); ip != nil {
		us.LastIP.Store(ip.String())
	}
}

// ---------- HTTP proxy ----------

var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func (m *Manager) handleHTTP(l *Listener, c net.Conn) {
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	user, pass, ok := parseProxyAuth(req.Header.Get("Proxy-Authorization"))
	var us *UserStat
	var why string
	if ok {
		us, why, ok = m.auth(l, c, user, pass)
	}
	if why != "" {
		fmt.Fprintf(c, "HTTP/1.1 403 Forbidden\r\nContent-Type: text/plain\r\nContent-Length: %d\r\nConnection: close\r\n\r\n%s", len(why), why)
		return
	}
	if !ok {
		io.WriteString(c, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"proxy\"\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	if req.Method == http.MethodConnect {
		up, err := m.dialer.Dial("tcp", req.Host)
		if err != nil {
			io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
			return
		}
		c.SetDeadline(time.Time{})
		io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
		m.pipe(io.ReadWriter(struct {
			io.Reader
			io.Writer
		}{br, c}), c, up, us)
		return
	}
	if req.URL.Host == "" {
		io.WriteString(c, "HTTP/1.1 400 Bad Request\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	host := req.URL.Host
	if req.URL.Port() == "" {
		host = net.JoinHostPort(req.URL.Hostname(), "80")
	}
	up, err := m.dialer.Dial("tcp", host)
	if err != nil {
		io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	for _, h := range hopHeaders {
		req.Header.Del(h)
	}
	req.Header.Set("Connection", "close")
	req.Close = true
	req.RequestURI = ""
	c.SetDeadline(time.Time{})
	if err := req.Write(up); err != nil {
		up.Close()
		return
	}
	m.pipe(io.ReadWriter(struct {
		io.Reader
		io.Writer
	}{br, c}), c, up, us)
}

func parseProxyAuth(h string) (string, string, bool) {
	const p = "Basic "
	if len(h) < len(p) || !strings.EqualFold(h[:len(p)], p) {
		return "", "", false
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(h[len(p):]))
	if err != nil {
		return "", "", false
	}
	u, pw, ok := strings.Cut(string(b), ":")
	return u, pw, ok
}

// ---------- SOCKS5 proxy ----------

func (m *Manager) handleSocks(l *Listener, c net.Conn) {
	br := bufio.NewReader(c)
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(br, hdr); err != nil || hdr[0] != 5 {
		return
	}
	methods := make([]byte, hdr[1])
	if _, err := io.ReadFull(br, methods); err != nil {
		return
	}
	hasUP := false
	for _, mm := range methods {
		if mm == 2 {
			hasUP = true
		}
	}
	if !hasUP {
		c.Write([]byte{5, 0xff})
		return
	}
	c.Write([]byte{5, 2})
	// RFC 1929
	v := make([]byte, 2)
	if _, err := io.ReadFull(br, v); err != nil || v[0] != 1 {
		return
	}
	ub := make([]byte, v[1])
	if _, err := io.ReadFull(br, ub); err != nil {
		return
	}
	pl, err := br.ReadByte()
	if err != nil {
		return
	}
	pb := make([]byte, pl)
	if _, err := io.ReadFull(br, pb); err != nil {
		return
	}
	us, _, ok := m.auth(l, c, string(ub), string(pb))
	if !ok {
		c.Write([]byte{1, 1})
		return
	}
	c.Write([]byte{1, 0})

	req := make([]byte, 4)
	if _, err := io.ReadFull(br, req); err != nil || req[0] != 5 {
		return
	}
	var host string
	switch req[3] {
	case 1:
		b := make([]byte, 4)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = net.IP(b).String()
	case 3:
		n, err := br.ReadByte()
		if err != nil {
			return
		}
		b := make([]byte, n)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = string(b)
	case 4:
		b := make([]byte, 16)
		if _, err := io.ReadFull(br, b); err != nil {
			return
		}
		host = net.IP(b).String()
	default:
		socksReply(c, 8)
		return
	}
	pbuf := make([]byte, 2)
	if _, err := io.ReadFull(br, pbuf); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(pbuf)
	if req[1] != 1 { // only CONNECT
		socksReply(c, 7)
		return
	}
	up, err := m.dialer.Dial("tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
	if err != nil {
		code := byte(1)
		var dnsErr *net.DNSError
		switch {
		case errors.As(err, &dnsErr):
			code = 4
		case strings.Contains(err.Error(), "refused"):
			code = 5
		case strings.Contains(err.Error(), "unreachable"):
			code = 3
		case strings.Contains(err.Error(), "timeout"):
			code = 6
		}
		socksReply(c, code)
		return
	}
	socksReply(c, 0)
	c.SetDeadline(time.Time{})
	m.pipe(io.ReadWriter(struct {
		io.Reader
		io.Writer
	}{br, c}), c, up, us)
}

func socksReply(c net.Conn, code byte) {
	c.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0})
}
