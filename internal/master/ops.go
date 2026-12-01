package master

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"sbpanel/internal/pb"
)

// ---------- usage reset cycles ----------

// defaultReset is the usage cycle of users created without one: monthly, on the day
// they were created.
const defaultReset = "month_rolling"

// Usage reset strategies: none, day, week (Mondays), month (the 1st), month_rolling (the day the
// account was created), month:N (day N, 1-31, clamped to the month's last day) and node:<id>
// (that node's monthly reset day, so users follow the machine's billing cycle).
func validReset(s string) bool {
	switch s {
	case "", "none", "day", "week", "month", "month_rolling":
		return true
	}
	if d, ok := strings.CutPrefix(s, "month:"); ok {
		n, err := strconv.Atoi(d)
		return err == nil && n >= 1 && n <= 31 && strconv.Itoa(n) == d
	}
	if id, ok := strings.CutPrefix(s, "node:"); ok {
		return id != "" && len(id) <= 64 && strings.Trim(id, "0123456789abcdefghijklmnopqrstuvwxyz-_") == ""
	}
	return false
}

// monthAnchor is the day of the month a monthly strategy resets on (0: not monthly). node:<id>
// must be resolved first (resolveReset).
func monthAnchor(strategy string, created time.Time, loc *time.Location) int {
	switch strategy {
	case "month":
		return 1
	case "month_rolling":
		return created.In(loc).Day()
	}
	if d, ok := strings.CutPrefix(strategy, "month:"); ok {
		n, _ := strconv.Atoi(d)
		return n
	}
	return 0
}

// nodeResetDays maps node id -> monthly reset day.
func (m *Master) nodeResetDays() map[string]int {
	days := map[string]int{}
	rows, err := m.db.Query(`SELECT id, reset_day FROM nodes`)
	if err != nil {
		return days
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var d int
		if rows.Scan(&id, &d) == nil {
			days[id] = d
		}
	}
	return days
}

// resolveReset turns node:<id> into month:<that node's reset day> (the 1st once the node is gone).
func resolveReset(strategy string, nodeDays map[string]int) string {
	id, ok := strings.CutPrefix(strategy, "node:")
	if !ok {
		return strategy
	}
	d := nodeDays[id]
	if d < 1 || d > 31 {
		d = 1
	}
	return "month:" + strconv.Itoa(d)
}

// periodStart is the beginning of the current billing period for a (resolved) strategy.
func periodStart(strategy string, created, t time.Time, loc *time.Location) (time.Time, bool) {
	t = t.In(loc)
	day := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, loc)
	switch strategy {
	case "day":
		return day, true
	case "week":
		wd := int(day.Weekday()+6) % 7 // Monday = 0
		return day.AddDate(0, 0, -wd), true
	}
	anchor := monthAnchor(strategy, created, loc)
	if anchor == 0 {
		return time.Time{}, false
	}
	start := monthDay(t.Year(), t.Month(), anchor, loc)
	if start.After(t) {
		pm := time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, loc).AddDate(0, -1, 0)
		start = monthDay(pm.Year(), pm.Month(), anchor, loc)
	}
	return start, true
}

// monthDay clamps the anchor day to the month length (Jan 31 -> Feb 28).
func monthDay(y int, mo time.Month, d int, loc *time.Location) time.Time {
	last := time.Date(y, mo+1, 0, 0, 0, 0, 0, loc).Day()
	if d > last {
		d = last
	}
	return time.Date(y, mo, d, 0, 0, 0, 0, loc)
}

func (m *Master) resetUsage(t time.Time) {
	type u struct {
		id, created, last int64
		strategy, status  string
	}
	us, _ := scanRows(m, `SELECT id, created_at, last_reset_at, reset_strategy, status FROM users WHERE reset_strategy NOT IN ('none','')`, nil,
		func(s func(...any) error) (u, error) {
			var x u
			return x, s(&x.id, &x.created, &x.last, &x.strategy, &x.status)
		})
	changed := false
	nodeDays := m.nodeResetDays()
	for _, x := range us {
		start, ok := periodStart(resolveReset(x.strategy, nodeDays), time.Unix(x.created, 0), t, m.loc)
		if !ok || x.last >= start.Unix() {
			continue
		}
		m.db.Exec(`UPDATE users SET used_up=0, used_down=0, last_reset_at=? WHERE id=?`, t.Unix(), x.id)
		resetUserLimits(m.db, x.id)
		changed = true // limits on the user's cycle give closed inbounds back
		addEvent(m.db, "usage_reset", x.id, "", x.strategy)
		if x.status == "limited" {
			m.recomputeStatus(x.id)
			changed = true
		}
	}
	if changed {
		m.reconcile()
	}
}

// ---------- node quota alerts ----------

func (m *Master) checkNodeQuota(t time.Time) {
	type n struct {
		id, name          string
		mode              string
		limit, day, level int64
	}
	ns, _ := scanRows(m, `SELECT id, name, traffic_mode, traffic_limit, reset_day, notified_quota FROM nodes WHERE traffic_limit>0`, nil,
		func(s func(...any) error) (n, error) {
			var x n
			return x, s(&x.id, &x.name, &x.mode, &x.limit, &x.day, &x.level)
		})
	for _, x := range ns {
		// the machine's metered traffic when the node reports it, else what users moved through it
		su := m.serverUsage(x.id, x.mode, int(x.day), t)
		used := su.Used
		if !su.Tracked {
			m.db.QueryRow(`SELECT COALESCE(SUM(up+down),0) FROM traffic_hour WHERE node_id=? AND ts>=?`, x.id, m.monthStart(t, int(x.day))).Scan(&used)
		}
		pct := used * 100 / x.limit
		level := int64(0)
		switch {
		case pct >= 100:
			level = 100
		case pct >= 80:
			level = 80
		}
		if level > x.level {
			addEvent(m.db, "node_quota", 0, x.id, fmt.Sprintf("%d%% (%s / %s)", pct, fmtBytesGo(used), fmtBytesGo(x.limit)))
		}
		if level != x.level {
			m.db.Exec(`UPDATE nodes SET notified_quota=? WHERE id=?`, level, x.id)
		}
	}
}

// ---------- device limits across nodes ----------

// deviceKey is what device limits count: the IPv4 address, or the /64 of an IPv6 one (a
// device rotates through temporary addresses inside it). Kept in step with the node's.
func deviceKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil || !a.Is6() || a.Is4In6() {
		return ip
	}
	p, _ := a.Prefix(64)
	return p.String()
}

// onlineByInbound is the live per-node snapshots as user id -> node -> inbound tag -> IPs.
// Nodes too old to report inbounds list theirs under "".
func (m *Master) onlineByInbound() map[int64]map[string]map[string][]string {
	out := map[int64]map[string]map[string][]string{}
	m.hub.mu.Lock()
	sessions := make([]*session, 0, len(m.hub.sessions))
	for _, s := range m.hub.sessions {
		sessions = append(sessions, s)
	}
	m.hub.mu.Unlock()
	for _, s := range sessions {
		_, _, _, online := s.snapshot()
		for _, u := range online {
			id := parseUserID(u.User)
			if out[id] == nil {
				out[id] = map[string]map[string][]string{}
			}
			byIn := map[string][]string{}
			for _, ii := range u.Inbounds {
				byIn[ii.Inbound] = append(byIn[ii.Inbound], ii.Ips...)
			}
			if len(u.Inbounds) == 0 {
				byIn[""] = u.Ips
			}
			out[id][s.nodeID] = byIn
		}
	}
	return out
}

// connsByInbound is one user's open connections now as node -> inbound tag -> count.
func (m *Master) connsByInbound(uid int64) map[string]map[string]int {
	out := map[string]map[string]int{}
	m.hub.mu.Lock()
	sessions := make([]*session, 0, len(m.hub.sessions))
	for _, s := range m.hub.sessions {
		sessions = append(sessions, s)
	}
	m.hub.mu.Unlock()
	for _, s := range sessions {
		_, _, _, online := s.snapshot()
		for _, u := range online {
			if parseUserID(u.User) != uid {
				continue
			}
			out[s.nodeID] = map[string]int{}
			for _, ii := range u.Inbounds {
				out[s.nodeID][ii.Inbound] += int(ii.Conns)
			}
		}
	}
	return out
}

// deviceSet is one user's devices in a limit's scope: device key -> node -> raw IPs.
type deviceSet map[string]map[string][]string

func (d deviceSet) add(node, ip string) {
	k := deviceKey(ip)
	if d[k] == nil {
		d[k] = map[string][]string{}
	}
	if !slices.Contains(d[k][node], ip) {
		d[k][node] = append(d[k][node], ip)
	}
}

// overLimit picks the devices beyond limit and returns them as node -> raw IPs to drop.
// reject: the devices seen first keep access; kick_oldest: the newest do.
func (m *Master) overLimit(uid int64, devs deviceSet, limit int, policy string) map[string][]string {
	if len(devs) <= limit {
		return nil
	}
	type seen struct {
		key   string
		first int64
	}
	ss := make([]seen, 0, len(devs))
	for k, nodes := range devs {
		f := int64(math.MaxInt64)
		for node, ips := range nodes {
			for _, ip := range ips {
				var t sql.NullInt64
				m.db.QueryRow(`SELECT first_seen FROM online_ip WHERE user_id=? AND node_id=? AND ip=?`, uid, node, ip).Scan(&t)
				if t.Valid && t.Int64 < f {
					f = t.Int64
				}
			}
		}
		ss = append(ss, seen{k, f})
	}
	sort.Slice(ss, func(i, j int) bool {
		if ss[i].first != ss[j].first {
			if policy == "kick_oldest" {
				return ss[i].first > ss[j].first
			}
			return ss[i].first < ss[j].first
		}
		return ss[i].key < ss[j].key
	})
	byNode := map[string][]string{}
	for _, s := range ss[limit:] {
		for node, ips := range devs[s.key] {
			byNode[node] = append(byNode[node], ips...)
		}
	}
	return byNode
}

// enforceDevices keeps each user's devices (all nodes) within the user's device limit and
// within the device limit of every traffic limit attached to them (on its inbounds).
func (m *Master) enforceDevices() {
	limits := map[int64]int{}
	rows, err := m.db.Query(`SELECT id, device_limit FROM users WHERE device_limit>0`)
	if err != nil {
		return
	}
	for rows.Next() {
		var id int64
		var l int
		rows.Scan(&id, &l)
		limits[id] = l
	}
	rows.Close()
	type ruleCap struct {
		id    int64
		name  string
		limit int
		tags  map[string]map[string]bool // node -> inbound tags
	}
	userRules := map[int64][]*ruleCap{}
	caps := map[int64]*ruleCap{}
	if rows, err := m.db.Query(`SELECT r.id, r.name, r.device_limit, i.node_id, i.tag FROM traffic_rules r
		JOIN traffic_rule_inbounds ri ON ri.rule_id=r.id JOIN inbounds i ON i.id=ri.inbound_id
		WHERE r.enabled=1 AND r.device_limit>0`); err == nil {
		for rows.Next() {
			var c ruleCap
			var node, tag string
			rows.Scan(&c.id, &c.name, &c.limit, &node, &tag)
			x := caps[c.id]
			if x == nil {
				c.tags = map[string]map[string]bool{}
				x = &c
				caps[c.id] = x
			}
			if x.tags[node] == nil {
				x.tags[node] = map[string]bool{}
			}
			x.tags[node][tag] = true
		}
		rows.Close()
	}
	if len(caps) > 0 {
		if rows, err := m.db.Query(`SELECT user_id, rule_id FROM user_rule_limits`); err == nil {
			for rows.Next() {
				var uid, rid int64
				rows.Scan(&uid, &rid)
				if c := caps[rid]; c != nil {
					userRules[uid] = append(userRules[uid], c)
				}
			}
			rows.Close()
		}
	}
	if len(limits) == 0 && len(userRules) == 0 {
		return
	}
	policy := settingOr(m.db, "device_policy", "reject")
	kick := func(uid int64, byNode map[string][]string, inbounds map[string]map[string]bool, what string) {
		for node, ips := range byNode {
			k := &pb.KickIPs{User: strconv.FormatInt(uid, 10), Ips: ips}
			for tag := range inbounds[node] {
				k.Inbounds = append(k.Inbounds, tag)
			}
			sort.Strings(k.Inbounds)
			if s := m.hub.session(node); s != nil {
				m.hub.trySend(s, &pb.MasterMsg{M: &pb.MasterMsg_KickIps{KickIps: k}})
			}
			sort.Strings(ips)
			m.eventOnce("device_limit", uid, node, what+strings.Join(ips, ","), 10*time.Minute)
		}
	}
	for uid, nodes := range m.onlineByInbound() {
		if limit, ok := limits[uid]; ok {
			all := deviceSet{}
			for node, byIn := range nodes {
				for _, ips := range byIn {
					for _, ip := range ips {
						all.add(node, ip)
					}
				}
			}
			kick(uid, m.overLimit(uid, all, limit, policy), nil, "")
		}
		for _, c := range userRules[uid] {
			in := deviceSet{}
			for node, byIn := range nodes {
				for tag, ips := range byIn {
					if c.tags[node][tag] {
						for _, ip := range ips {
							in.add(node, ip)
						}
					}
				}
			}
			kick(uid, m.overLimit(uid, in, c.limit, policy), c.tags, c.name+": ")
		}
	}
}

var (
	onceMu   sync.Mutex
	onceSeen = map[string]time.Time{}
)

// eventOnce records an event at most once per window for the same key.
func (m *Master) eventOnce(kind string, uid int64, node, detail string, window time.Duration) {
	k := fmt.Sprintf("%s|%d|%s|%s", kind, uid, node, detail)
	onceMu.Lock()
	if t, ok := onceSeen[k]; ok && time.Since(t) < window {
		onceMu.Unlock()
		return
	}
	onceSeen[k] = time.Now()
	onceMu.Unlock()
	addEvent(m.db, kind, uid, node, detail)
}

// ---------- notifications ----------

var eventHook func(kind string, userID int64, nodeID, detail string)

// eventText titles notifications; the text after the emoji is a catalog key (i18n_zh.go).
var eventText = map[string]string{
	"node_offline": "🔴 Node offline", "node_online": "🟢 Node back online", "quota_exceeded": "⚠️ User out of traffic", "user_expired": "⌛ User expired",
	"users_expired": "⌛ Users expired", "node_quota": "📈 Node monthly traffic alert", "apply_failed": "❗ Node config deploy failed", "device_limit": "📱 Device limit exceeded",
	"node_enrolled": "🆕 Node enrolled", "usage_reset": "🔄 Usage reset", "user_reactivated": "✅ User reactivated",
	"cert_renewed": "🔐 Certificate renewed", "cert_renew_failed": "❗ Certificate renewal failed", "cert_expiring": "⏳ Certificate expiring",
	"inbound_unreachable": "🔴 Inbound unreachable", "inbound_recovered": "🟢 Inbound recovered",
	"limit_exceeded":   "🚧 Line limit used up",
	"update_available": "🆕 New sbpanel version", "panel_upgraded": "⬆️ Panel upgraded", "panel_upgrade_failed": "❗ Panel upgrade failed",
	"node_upgraded": "⬆️ Node upgraded", "node_upgrade_failed": "❗ Node upgrade failed",
}

// notifyLang is the language of Telegram / webhook notifications: that of the last admin sign-in
// (recorded by apiLogin), English by default.
func (m *Master) notifyLang() string {
	return langFromTag(settingOr(m.db, "admin_lang", langEN))
}

func (m *Master) onEvent(kind string, userID int64, nodeID, detail string) {
	enabled := settingOr(m.db, "notify_events", publicSettings["notify_events"])
	if !strings.Contains(","+enabled+",", ","+kind+",") {
		return
	}
	select {
	case <-m.quit:
		return // shutting down
	default:
	}
	m.bg.Add(1)
	go func() {
		defer m.bg.Done()
		if kind == "node_offline" {
			// ignore restarts and short blips
			select {
			case <-time.After(60 * time.Second):
			case <-m.quit:
				return
			}
			if m.hub.session(nodeID) != nil {
				return
			}
		}
		m.sendNotify(m.formatEvent(kind, userID, nodeID, detail))
	}()
}

func (m *Master) formatEvent(kind string, userID int64, nodeID, detail string) string {
	lang := m.notifyLang()
	title := eventText[kind]
	if title == "" {
		title = kind
	} else if emoji, text, ok := strings.Cut(title, " "); ok {
		title = emoji + " " + T(lang, text)
	}
	var parts []string
	if nodeID != "" {
		var n string
		m.db.QueryRow(`SELECT name FROM nodes WHERE id=?`, nodeID).Scan(&n)
		parts = append(parts, T(lang, "Node: %s", nz(n, nodeID)))
	}
	if userID > 0 {
		var u string
		m.db.QueryRow(`SELECT username FROM users WHERE id=?`, userID).Scan(&u)
		parts = append(parts, T(lang, "User: %s", nz(u, fmtID(userID))))
	}
	if detail != "" {
		parts = append(parts, L(lang, detail))
	}
	return settingOr(m.db, "sub_title", "sbpanel") + " · " + title + "\n" + strings.Join(parts, "\n")
}

var notifyClient = guardedClient(15 * time.Second) // webhook URLs are user-configured (netguard.go)

func (m *Master) sendNotify(text string) error {
	var errs []string
	tok := settingOr(m.db, "tg_token", "")
	chat := settingOr(m.db, "tg_chat", "")
	if tok != "" && chat != "" {
		resp, err := notifyClient.PostForm("https://api.telegram.org/bot"+tok+"/sendMessage", url.Values{"chat_id": {chat}, "text": {text}})
		if err != nil {
			errs = append(errs, "telegram: "+strings.ReplaceAll(err.Error(), tok, "***"))
		} else {
			if resp.StatusCode != 200 {
				b, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
				errs = append(errs, fmt.Sprintf("telegram: HTTP %d %s", resp.StatusCode, b))
			}
			resp.Body.Close()
		}
	}
	if hook := settingOr(m.db, "webhook_url", ""); hook != "" {
		b, _ := json.Marshal(map[string]any{"text": text, "ts": now()})
		resp, err := notifyClient.Post(hook, "application/json", bytes.NewReader(b))
		if err != nil {
			errs = append(errs, "webhook: "+err.Error())
		} else {
			if resp.StatusCode >= 300 {
				errs = append(errs, fmt.Sprintf("webhook: HTTP %d", resp.StatusCode))
			}
			resp.Body.Close()
		}
	}
	if len(errs) > 0 {
		m.log.Printf("notify: %s", strings.Join(errs, "; "))
		return fmt.Errorf("%s", strings.Join(errs, "; "))
	}
	return nil
}

func (m *Master) apiNotifyTest(w http.ResponseWriter, r *http.Request) {
	if settingOr(m.db, "tg_token", "") == "" && settingOr(m.db, "webhook_url", "") == "" {
		writeErr(w, 400, "No Telegram or webhook is configured yet")
		return
	}
	if err := m.sendNotify(settingOr(m.db, "sub_title", "sbpanel") + " · " + T(reqLang(r), "Test notification") + "\n" + T(reqLang(r), "The notification channel works.")); err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// ---------- backup ----------

func (m *Master) apiBackup(w http.ResponseWriter, r *http.Request) {
	tmp := filepath.Join(m.cfg.DataDir, fmt.Sprintf("backup-%d.db", time.Now().UnixNano()))
	defer os.Remove(tmp)
	if _, err := m.db.Exec(`VACUUM INTO ?`, tmp); errf(w, err) {
		return
	}
	f, err := os.Open(tmp)
	if errf(w, err) {
		return
	}
	defer f.Close()
	m.audit(r, "backup.download", "", "")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=sbmaster-%s.db", time.Now().In(m.loc).Format("20060102-1504")))
	io.Copy(w, f)
}

// ---------- live connections ----------

func (m *Master) apiNodeConns(w http.ResponseWriter, r *http.Request) {
	s := m.hub.session(r.PathValue("id"))
	if s == nil {
		writeErr(w, 409, "Node is offline")
		return
	}
	s.mu.Lock()
	wasWatching := time.Now().Before(s.watchUntil)
	s.watchUntil = time.Now().Add(15 * time.Second)
	snap := s.conns
	s.mu.Unlock()
	if !wasWatching {
		m.hub.trySend(s, &pb.MasterMsg{M: &pb.MasterMsg_Watch{Watch: &pb.Watch{On: true}}})
	}
	users, _ := m.labels()
	type conn struct {
		*pb.ConnInfo
		Username string `json:"username"`
	}
	out := []conn{}
	var total int64
	if snap != nil {
		total = snap.Total
		for _, c := range snap.Conns {
			if c.User == probeUser { // probe sightings are not part of total
				continue
			}
			out = append(out, conn{c, users[parseUserID(c.User)]})
		}
	}
	writeJSON(w, 200, map[string]any{"conns": out, "total": total, "ready": snap != nil})
}

func (m *Master) apiCloseConns(w http.ResponseWriter, r *http.Request) {
	var req struct {
		IDs []uint64 `json:"ids"`
	}
	if err := readJSON(r, &req); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	s := m.hub.session(r.PathValue("id"))
	if s == nil {
		writeErr(w, 409, "Node is offline")
		return
	}
	m.hub.trySend(s, &pb.MasterMsg{M: &pb.MasterMsg_CloseConns{CloseConns: &pb.CloseConns{Ids: req.IDs}}})
	m.audit(r, "conn.close", r.PathValue("id"), fmt.Sprint(req.IDs))
	writeJSON(w, 200, map[string]bool{"ok": true})
}
