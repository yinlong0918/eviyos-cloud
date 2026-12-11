package main

import (
	"encoding/json"
	"errors"
	mqtt "github.com/eclipse/paho.mqtt.golang"
	"log"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

var physicalID = regexp.MustCompile(`^EVIYOS-[0-9A-F]{12}$`)
var sessionID = regexp.MustCompile(`^[0-9a-f]{24}$`)

// Metadata is separate from the existing devices table to preserve WS databases.
type DeviceMetadata struct {
	Transport       string         `json:"transport,omitempty"`
	HardwareVersion string         `json:"hardware_version,omitempty"`
	HardwareProfile string         `json:"hardware_profile,omitempty"`
	Capabilities    []string       `json:"capabilities,omitempty"`
	Simulated       bool           `json:"simulated"`
	Telemetry       map[string]any `json:"telemetry,omitempty"`
	LastHeartbeat   int64          `json:"last_heartbeat,omitempty"`
	ConnectionState string         `json:"connection_state"`
}

func (s *Store) metadata(id string) DeviceMetadata {
	var raw string
	var m DeviceMetadata
	if s.db.QueryRow(`SELECT payload FROM device_metadata WHERE device_id=?`, id).Scan(&raw) == nil {
		_ = json.Unmarshal([]byte(raw), &m)
	}
	return m
}
func (s *Store) saveMetadata(id string, m DeviceMetadata) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(`INSERT INTO device_metadata(device_id,payload) VALUES(?,?) ON CONFLICT(device_id) DO UPDATE SET payload=excluded.payload`, id, string(b))
	return err
}
func (h *Hub) Metadata(id string) DeviceMetadata {
	m := h.store.metadata(id)
	h.mu.RLock()
	defer h.mu.RUnlock()
	d := h.devs[id]
	m.ConnectionState = "offline"
	if d != nil {
		m.Transport = d.transport
		m.LastHeartbeat = d.lastHB.Unix()
		m.ConnectionState = "online"
	}
	if m.Transport == "mqtt" && !h.mqttReady {
		m.ConnectionState = "unknown"
	}
	return m
}

type mqttPacket struct {
	topic     string
	payload   []byte
	retained  bool
	arrivedUS int64
}
type mqttBridge struct {
	prefix   string
	hub      *Hub
	client   mqtt.Client
	incoming chan mqttPacket
	// Protects retired sessions against delayed login/LWT replay within this process.
	retired map[string]map[string]bool
	mu      sync.Mutex
}

func StartMQTT(h *Hub, addr string) error {
	uri := os.Getenv("EVIYOS_MQTT_URI")
	if uri == "" {
		log.Print("[mqtt] disabled (EVIYOS_MQTT_URI unset)")
		return nil
	}
	if os.Getenv("EVIYOS_MQTT_USER") == "" || os.Getenv("EVIYOS_MQTT_PASSWORD") == "" {
		return errors.New("broker credentials missing")
	}
	if _, err := h.store.db.Exec(`CREATE TABLE IF NOT EXISTS device_metadata(device_id TEXT PRIMARY KEY,payload TEXT NOT NULL)`); err != nil {
		return err
	}
	// clientID derived from listen port so parallel instances (e.g. :6035 test
	// copy) don't kick each other off the broker.
	clientID := "eviyos-cloud-" + strings.NewReplacer(":", "", ".", "", "/", "").Replace(addr)
	_, err := startMQTT(h, uri, os.Getenv("EVIYOS_MQTT_USER"), os.Getenv("EVIYOS_MQTT_PASSWORD"), clientID)
	return err
}
func startMQTT(h *Hub, uri, user, password, clientID string) (mqtt.Client, error) {
	prefix := "eviyos"
	if strings.HasSuffix(clientID, "6035") {
		prefix = "eviyos/test"
	}
	b := &mqttBridge{prefix: prefix, hub: h, incoming: make(chan mqttPacket, 128), retired: map[string]map[string]bool{}}
	go func() {
		for p := range b.incoming {
			b.handle(p)
		}
	}()
	options := mqtt.NewClientOptions().AddBroker(uri).SetClientID(clientID).SetUsername(user).SetPassword(password).SetCleanSession(true).SetAutoReconnect(true).SetConnectRetry(true).SetConnectRetryInterval(5 * time.Second).SetKeepAlive(15 * time.Second).SetOrderMatters(false)
	options.SetConnectionLostHandler(func(_ mqtt.Client, _ error) {
		h.mu.Lock()
		h.mqttReady = false
		h.mu.Unlock()
		log.Print("[mqtt] subscriber unavailable; device state unknown")
	})
	options.SetOnConnectHandler(func(c mqtt.Client) {
		token := c.Subscribe(b.topicPrefix()+"/+/+", 1, func(_ mqtt.Client, m mqtt.Message) {
			if len(m.Payload()) > 4096 || m.Retained() {
				return
			}
			parts := strings.Split(strings.TrimPrefix(m.Topic(), b.topicPrefix()+"/"), "/")
			if len(parts) != 2 {
				return
			}
			switch parts[1] {
			case "login", "heartbeat", "telemetry", "status", "rsp", "event", "time_req":
			default:
				return
			}
			p := mqttPacket{topic: m.Topic(), payload: append([]byte(nil), m.Payload()...), arrivedUS: serverTimeUS()}
			select {
			case b.incoming <- p:
			default:
				log.Print("[mqtt] input queue full")
			}
		})
		if !token.WaitTimeout(5*time.Second) || token.Error() != nil {
			h.mu.Lock()
			h.mqttReady = false
			h.mu.Unlock()
			log.Print("[mqtt] subscription failed")
			return
		}
		h.mu.Lock()
		h.mqttReady = true
		h.mu.Unlock()
		log.Print("[mqtt] subscriber ready")
	})
	b.client = mqtt.NewClient(options)
	b.client.Connect() // ConnectRetry retries without blocking the HTTP service.
	return b.client, nil
}
func (b *mqttBridge) publish(id, suffix string, m *DevMsg) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	token := b.client.Publish(b.topicPrefix()+"/"+id+"/"+suffix, 1, false, raw)
	if !token.WaitTimeout(3 * time.Second) {
		return errors.New("MQTT publish timeout")
	}
	return token.Error()
}
func (b *mqttBridge) login(id string, m DevMsg) {
	h := b.hub
	reject := func(reason string) {
		_ = b.publish(id, "auth", &DevMsg{Type: "login_err", Session: m.Session, Error: reason})
	}
	if !sessionID.MatchString(m.Session) || m.Uptime < 0 || len(m.FW) > 32 || !((m.HardwareVersion == "1.0.0" && m.HardwareProfile == "legacy") || (m.HardwareVersion == "2.0.0" && m.HardwareProfile == "tof_motor")) {
		reject("invalid_identity")
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.retired[id][m.Session] {
		reject("retired_session")
		return
	}
	h.mu.RLock()
	old := h.devs[id]
	h.mu.RUnlock()
	var issued string
	if old != nil && old.transport == "mqtt" && old.session == m.Session && m.Secret == "" && old.issuedSecret != "" {
		issued = old.issuedSecret
	} else if !h.store.DeviceExists(id) {
		issued = randHex(16)
		if err := h.store.RegisterDevice(id, sha256hex(issued), m.FW, m.IP); err != nil {
			reject("register_failed")
			return
		}
	} else {
		hash, err := h.store.DeviceSecretHash(id)
		if err != nil || m.Secret == "" || sha256hex(m.Secret) != hash {
			reject("bad_secret")
			return
		}
	}
	if old != nil && old.transport == "mqtt" && old.session == m.Session {
		// Periodic login recovers backend restarts; it does not replace command state.
		if h.ota != nil {
			h.ota.OnLogin(id, m.FW, m.HardwareVersion, m.HardwareProfile, m.Session)
		}
		_ = b.publish(id, "auth", &DevMsg{Type: "login_ok", Session: m.Session, Secret: issued, Bound: h.store.DeviceBound(id)})
		return
	}
	d := &DevConn{id: id, transport: "mqtt", session: m.Session, fw: m.FW, lastHB: time.Now(), uptime: m.Uptime, uptimeAt: time.Now(), issuedSecret: issued}
	d.send = func(msg *DevMsg) error {
		if msg.Type != "cmd" && msg.Type != "bound" && msg.Type != "unbound" {
			return errors.New("unsupported physical capability")
		}
		copy := *msg
		copy.Session = d.session
		h.mu.RLock()
		copy.ExpiresUptime = d.uptime + int64(time.Since(d.uptimeAt)/time.Second) + 12
		current := h.devs[id] == d && h.mqttReady
		h.mu.RUnlock()
		if !current {
			return errors.New("device session changed or MQTT unavailable")
		}
		return b.publish(id, "cmd", &copy)
	}
	meta := h.store.metadata(id)
	meta.Transport = "mqtt"
	meta.HardwareVersion = m.HardwareVersion
	meta.HardwareProfile = m.HardwareProfile
	meta.Capabilities = m.Capabilities
	meta.Simulated = id == "GL000-0000000000"
	meta.LastHeartbeat = time.Now().Unix()
	if err := h.store.saveMetadata(id, meta); err != nil {
		reject("metadata_failed")
		return
	}
	h.mu.Lock()
	h.devs[id] = d
	h.mu.Unlock()
	if old != nil {
		old.close()
		if old.transport == "mqtt" && old.session != m.Session {
			if b.retired[id] == nil {
				b.retired[id] = map[string]bool{}
			}
			b.retired[id][old.session] = true
		}
	}
	h.store.TouchDevice(id, m.FW, m.IP)
	h.store.LogEvent(id, "login", `{"transport":"mqtt"}`)
	if err := b.publish(id, "auth", &DevMsg{Type: "login_ok", Session: m.Session, Secret: issued, Bound: h.store.DeviceBound(id)}); err != nil {
		log.Printf("[mqtt] %s auth delivery failed", id)
	}
	log.Printf("[mqtt] %s online fw=%s hw=%s", id, m.FW, m.HardwareVersion)
	if h.media != nil {
		h.media.OnLogin(id, m.Session)
	}
	if h.ota != nil {
		h.ota.OnLogin(id, m.FW, m.HardwareVersion, m.HardwareProfile, m.Session)
	}
}
func (b *mqttBridge) topicPrefix() string {
	if b.prefix == "" {
		return "eviyos"
	}
	return b.prefix
}
func (b *mqttBridge) handle(p mqttPacket) {
	if !strings.HasPrefix(p.topic, b.topicPrefix()+"/") {
		return
	}
	parts := strings.Split(strings.TrimPrefix(p.topic, b.topicPrefix()+"/"), "/")
	if len(parts) != 2 || p.retained || len(p.payload) > 4096 {
		return
	}
	id, kind := parts[0], parts[1]
	if !physicalID.MatchString(id) && id != "GL000-0000000000" {
		return
	}
	var m DevMsg
	if json.Unmarshal(p.payload, &m) != nil || (m.DeviceID != "" && m.DeviceID != id) {
		return
	}
	if kind == "login" {
		if m.Type == "login" {
			b.login(id, m)
		}
		return
	}
	h := b.hub
	h.mu.Lock()
	d := h.devs[id]
	if d == nil || d.transport != "mqtt" || d.session != m.Session {
		h.mu.Unlock()
		return
	}
	if kind == "status" {
		if m.Online != nil && !*m.Online {
			delete(h.devs, id)
		}
		h.mu.Unlock()
		return
	}
	if kind == "heartbeat" || kind == "telemetry" {
		if m.Uptime < d.uptime {
			h.mu.Unlock()
			return
		}
		d.lastHB = time.Now()
		d.uptime = m.Uptime
		d.uptimeAt = time.Now()
		if kind == "telemetry" {
			copy := m
			d.hb = &copy
		}
	}
	pending := h.pending[m.ID]
	h.mu.Unlock()
	m.DeviceID = id
	m.FW = d.fw
	switch kind {
	case "time_req":
		if m.Type == "time_req" && m.T1 > 0 && p.arrivedUS > 0 {
			_ = b.publish(id, "time_rsp", &DevMsg{Type: "time_rsp", DeviceID: id, Session: m.Session, T1: m.T1, T2: p.arrivedUS, T3: serverTimeUS()})
		}
	case "heartbeat", "telemetry":
		if h.media != nil && m.MediaDownload != nil {
			h.media.RecordEvent(id, "media_progress", map[string]any{"media_download": m.MediaDownload})
		}
		h.store.TouchDevice(id, d.fw, m.IP)
		meta := h.store.metadata(id)
		meta.LastHeartbeat = time.Now().Unix()
		if kind == "telemetry" {
			raw, _ := json.Marshal(m)
			_ = json.Unmarshal(raw, &meta.Telemetry)
			delete(meta.Telemetry, "secret")
			delete(meta.Telemetry, "session")
			h.store.LogHeartbeat(&m)
		}
		if err := h.store.saveMetadata(id, meta); err != nil {
			log.Printf("[mqtt] %s state persistence failed", id)
		}
	case "rsp":
		if pending.ch != nil && pending.device == d {
			select {
			case pending.ch <- m:
			default:
			}
		}
	case "event":
		if h.media != nil {
			h.media.RecordEvent(id, m.Event, m.Data)
		}
		if h.ota != nil {
			h.ota.RecordEvent(id, m.Event, m.Data)
		}
		raw, _ := json.Marshal(m.Data)
		h.store.LogEvent(id, m.Event, string(raw))

	}
}
