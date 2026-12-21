package main

import (
	"database/sql"
	"errors"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

type Store struct{ db *sql.DB }

type DeviceRow struct {
	DeviceID  string
	FW        string
	FirstSeen int64
	LastSeen  int64
	LastIP    string
}

func OpenStore(path string) (*Store, error) {
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)")
	if err != nil {
		return nil, err
	}
	s := &Store{db: db}
	return s, s.migrate()
}

func (s *Store) migrate() error {
	_, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS device_metadata(device_id TEXT PRIMARY KEY,payload TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS users(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  username TEXT UNIQUE NOT NULL,
  pass_hash TEXT NOT NULL,
  created_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS sessions(
  token TEXT PRIMARY KEY,
  user_id INTEGER NOT NULL,
  expires_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS devices(
  device_id TEXT PRIMARY KEY,
  secret_hash TEXT NOT NULL,
  fw TEXT DEFAULT '',
  first_seen INTEGER NOT NULL,
  last_seen INTEGER NOT NULL,
  last_ip TEXT DEFAULT '');
CREATE TABLE IF NOT EXISTS bindings(
  user_id INTEGER NOT NULL,
  device_id TEXT NOT NULL,
  created_at INTEGER NOT NULL,
  PRIMARY KEY(user_id, device_id));
CREATE TABLE IF NOT EXISTS bind_codes(
  code TEXT PRIMARY KEY,
  device_id TEXT NOT NULL,
  expires_at INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS heartbeats(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  device_id TEXT NOT NULL,
  ts INTEGER NOT NULL,
  fw TEXT, ip TEXT, rssi INTEGER,
  top REAL, bot REAL, playing TEXT, uptime INTEGER);
CREATE TABLE IF NOT EXISTS cmd_log(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  device_id TEXT NOT NULL,
  user_id INTEGER,
  cmd TEXT, arg TEXT, ok INTEGER, out TEXT, ts INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS events(
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  device_id TEXT NOT NULL,
  ts INTEGER NOT NULL,
  event TEXT, data TEXT);
CREATE INDEX IF NOT EXISTS idx_hb_dev ON heartbeats(device_id, ts);
CREATE INDEX IF NOT EXISTS idx_ev_dev ON events(device_id, ts);`)
	return err
}

// ---- users / sessions ----

func (s *Store) CreateUser(username, passHash string) (int64, error) {
	r, err := s.db.Exec(`INSERT INTO users(username,pass_hash,created_at) VALUES(?,?,?)`,
		username, passHash, time.Now().Unix())
	if err != nil {
		return 0, err
	}
	return r.LastInsertId()
}

func (s *Store) UserByName(username string) (int64, string, error) {
	var id int64
	var hash string
	err := s.db.QueryRow(`SELECT id,pass_hash FROM users WHERE username=?`, username).Scan(&id, &hash)
	return id, hash, err
}

func (s *Store) CreateSession(token string, userID int64, ttl time.Duration) {
	s.db.Exec(`INSERT INTO sessions(token,user_id,expires_at) VALUES(?,?,?)`,
		token, userID, time.Now().Add(ttl).Unix())
}

func (s *Store) SessionUser(token string) (int64, bool) {
	var uid int64
	var exp int64
	if s.db.QueryRow(`SELECT user_id,expires_at FROM sessions WHERE token=?`, token).Scan(&uid, &exp) != nil {
		return 0, false
	}
	if time.Now().Unix() > exp {
		s.db.Exec(`DELETE FROM sessions WHERE token=?`, token)
		return 0, false
	}
	return uid, true
}

// ---- devices ----

var ErrDeviceNotFound = errors.New("device not found")

func (s *Store) RegisterDevice(deviceID, secretHash, fw, ip string) error {
	now := time.Now().Unix()
	_, err := s.db.Exec(`INSERT INTO devices(device_id,secret_hash,fw,first_seen,last_seen,last_ip)
	  VALUES(?,?,?,?,?,?)`, deviceID, secretHash, fw, now, now, ip)
	return err
}

func (s *Store) DeviceSecretHash(deviceID string) (string, error) {
	var h string
	err := s.db.QueryRow(`SELECT secret_hash FROM devices WHERE device_id=?`, deviceID).Scan(&h)
	return h, err
}

func (s *Store) TouchDevice(deviceID, fw, ip string) {
	s.db.Exec(`UPDATE devices SET last_seen=?,fw=?,last_ip=? WHERE device_id=?`,
		time.Now().Unix(), fw, ip, deviceID)
}

func (s *Store) UpdateDeviceSecret(deviceID, secretHash string) error {
	_, err := s.db.Exec(`UPDATE devices SET secret_hash=? WHERE device_id=?`, secretHash, deviceID)
	return err
}

func (s *Store) DeviceExists(deviceID string) bool {
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM devices WHERE device_id=?`, deviceID).Scan(&n)
	return n > 0
}

// ---- bindings ----

func (s *Store) IsBound(userID int64, deviceID string) bool {
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM bindings WHERE user_id=? AND device_id=?`, userID, deviceID).Scan(&n)
	return n > 0
}

func (s *Store) DeviceBound(deviceID string) bool {
	var n int
	s.db.QueryRow(`SELECT COUNT(*) FROM bindings WHERE device_id=?`, deviceID).Scan(&n)
	return n > 0
}

func (s *Store) Bind(userID int64, deviceID string) error {
	_, err := s.db.Exec(`INSERT OR IGNORE INTO bindings(user_id,device_id,created_at) VALUES(?,?,?)`,
		userID, deviceID, time.Now().Unix())
	return err
}

func (s *Store) Unbind(userID int64, deviceID string) {
	s.db.Exec(`DELETE FROM bindings WHERE user_id=? AND device_id=?`, userID, deviceID)
}

func (s *Store) UserDevices(userID int64) ([]DeviceRow, error) {
	rows, err := s.db.Query(`SELECT d.device_id,d.fw,d.first_seen,d.last_seen,d.last_ip
	  FROM devices d JOIN bindings b ON b.device_id=d.device_id
	  WHERE b.user_id=? ORDER BY d.device_id ASC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeviceRow
	for rows.Next() {
		var d DeviceRow
		if err := rows.Scan(&d.DeviceID, &d.FW, &d.FirstSeen, &d.LastSeen, &d.LastIP); err == nil {
			out = append(out, d)
		}
	}
	return out, nil
}

// AllDevices lists every registered device (debug/admin view).
func (s *Store) AllDevices() ([]DeviceRow, error) {
	rows, err := s.db.Query(`SELECT device_id,fw,first_seen,last_seen,last_ip
	  FROM devices ORDER BY device_id ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DeviceRow
	for rows.Next() {
		var d DeviceRow
		if err := rows.Scan(&d.DeviceID, &d.FW, &d.FirstSeen, &d.LastSeen, &d.LastIP); err == nil {
			out = append(out, d)
		}
	}
	return out, nil
}

// ---- bind codes ----

func (s *Store) SaveBindCode(code, deviceID string, ttl int) {
	s.db.Exec(`INSERT OR REPLACE INTO bind_codes(code,device_id,expires_at) VALUES(?,?,?)`,
		code, deviceID, time.Now().Unix()+int64(ttl))
}

func (s *Store) ConsumeBindCode(code string) (string, bool) {
	var deviceID string
	var exp int64
	if s.db.QueryRow(`SELECT device_id,expires_at FROM bind_codes WHERE code=?`, code).Scan(&deviceID, &exp) != nil {
		return "", false
	}
	s.db.Exec(`DELETE FROM bind_codes WHERE code=?`, code)
	if time.Now().Unix() > exp {
		return "", false
	}
	return deviceID, true
}

// PendingBindCodes lists unexpired codes (dev-debug helper; restrict in prod).
func (s *Store) PendingBindCodes() []map[string]any {
	rows, err := s.db.Query(`SELECT code,device_id,expires_at FROM bind_codes
	  WHERE expires_at > ? ORDER BY expires_at DESC`, time.Now().Unix())
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var code, dev string
		var exp int64
		if rows.Scan(&code, &dev, &exp) == nil {
			out = append(out, map[string]any{"code": code, "device_id": dev, "expires_in": exp - time.Now().Unix()})
		}
	}
	return out
}

// ---- telemetry / logs ----

func (s *Store) LogHeartbeat(m *DevMsg) {
	s.db.Exec(`INSERT INTO heartbeats(device_id,ts,fw,ip,rssi,top,bot,playing,uptime)
	  VALUES(?,?,?,?,?,?,?,?,?)`, m.DeviceID, time.Now().Unix(), m.FW, m.IP, m.RSSI, m.Top, m.Bot, m.Playing, m.Uptime)
}

func (s *Store) LogCmd(deviceID string, userID int64, cmd, arg string, ok bool, out string) {
	// Also covers the generic command console and legacy simulator Wi-Fi replies.
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(cmd)), "wifi") {
		arg = "[redacted]"
		out = "[Wi-Fi command response omitted]"
	}
	s.db.Exec(`INSERT INTO cmd_log(device_id,user_id,cmd,arg,ok,out,ts) VALUES(?,?,?,?,?,?,?)`,
		deviceID, userID, cmd, arg, map[bool]int{true: 1, false: 0}[ok], out, time.Now().Unix())
}

func (s *Store) LogEvent(deviceID, event, data string) {
	s.db.Exec(`INSERT INTO events(device_id,ts,event,data) VALUES(?,?,?,?)`,
		deviceID, time.Now().Unix(), event, data)
}

// Latest heartbeat rows for a device (small, for status page).
func (s *Store) RecentHeartbeats(deviceID string, limit int) []map[string]any {
	rows, err := s.db.Query(`SELECT ts,fw,ip,rssi,top,bot,playing,uptime
	  FROM heartbeats WHERE device_id=? ORDER BY ts DESC LIMIT ?`, deviceID, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var ts, uptime int64
		var fw, ip, playing string
		var rssi int
		var top, bot float64
		if rows.Scan(&ts, &fw, &ip, &rssi, &top, &bot, &playing, &uptime) == nil {
			out = append(out, map[string]any{"ts": ts, "fw": fw, "ip": ip, "rssi": rssi,
				"top": top, "bot": bot, "playing": playing, "uptime": uptime})
		}
	}
	return out
}

// DeviceRowByID fetches a single device row (for log headers etc.).
func (s *Store) DeviceRowByID(deviceID string) (DeviceRow, bool) {
	var d DeviceRow
	ok := s.db.QueryRow(`SELECT device_id,fw,first_seen,last_seen,last_ip
	  FROM devices WHERE device_id=?`, deviceID).
		Scan(&d.DeviceID, &d.FW, &d.FirstSeen, &d.LastSeen, &d.LastIP) == nil
	return d, ok
}

// DeviceLog merges events and cmd_log into one timeline (newest first).
// Columns: ts, kind('evt'|'cmd'), a(event name | 'cmd arg'), b(data | ok/err),
// c(” | out), user(username who issued the cmd, ” for events).
func (s *Store) DeviceLog(deviceID string, limit int) []map[string]any {
	rows, err := s.db.Query(`SELECT ts,'evt' AS kind,event,data,'','' FROM events WHERE device_id=?
	  UNION ALL
	  SELECT c.ts,'cmd',trim(c.cmd||' '||IFNULL(c.arg,'')),CASE WHEN c.ok=1 THEN 'ok' ELSE 'err' END,IFNULL(c.out,''),IFNULL(u.username,'')
	  FROM cmd_log c LEFT JOIN users u ON u.id=c.user_id WHERE c.device_id=? ORDER BY ts DESC LIMIT ?`, deviceID, deviceID, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var ts int64
		var kind, a, b, c, user string
		if rows.Scan(&ts, &kind, &a, &b, &c, &user) == nil {
			out = append(out, map[string]any{"ts": ts, "kind": kind, "a": a, "b": b, "c": c, "user": user})
		}
	}
	return out
}

func (s *Store) RecentEvents(deviceID string, limit int) []map[string]any {
	rows, err := s.db.Query(`SELECT ts,event,data FROM events WHERE device_id=? ORDER BY ts DESC LIMIT ?`, deviceID, limit)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var ts int64
		var ev, data string
		if rows.Scan(&ts, &ev, &data) == nil {
			out = append(out, map[string]any{"ts": ts, "event": ev, "data": data})
		}
	}
	return out
}
