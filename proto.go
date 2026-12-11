package main

// Device <-> cloud wire protocol (JSON text frames over WebSocket /ws/device,
// plus binary frames = raw 25600-byte display frame).
// This mirrors docs/04-cloud-design.md; firmware side should match exactly.

type DevMsg struct {
	CloudEnv         string         `json:"cloud_env,omitempty"`
	MediaDownload    map[string]any `json:"media_download,omitempty"`
	T1               int64          `json:"t1,omitempty"`
	T2               int64          `json:"t2,omitempty"`
	T3               int64          `json:"t3,omitempty"`
	ClockReady       bool           `json:"clock_ready,omitempty"`
	ClockRTT         int64          `json:"clock_rtt_us,omitempty"`
	Session          string         `json:"session,omitempty"`
	ExpiresUptime    int64          `json:"expires_uptime,omitempty"`
	HardwareVersion  string         `json:"hardware_version,omitempty"`
	HardwareProfile  string         `json:"hardware_profile,omitempty"`
	Capabilities     []string       `json:"capabilities,omitempty"`
	Simulated        bool           `json:"simulated,omitempty"`
	Online           *bool          `json:"online,omitempty"`
	State            string         `json:"state,omitempty"`
	Mode             string         `json:"mode,omitempty"`
	BoardTemperature *float64       `json:"board_temperature,omitempty"`
	Voltage          *float64       `json:"voltage,omitempty"`
	FanDuty          int            `json:"fan_duty,omitempty"`
	SDMounted        bool           `json:"sd_mounted,omitempty"`
	Frame            int64          `json:"frame,omitempty"`
	OTA              map[string]any `json:"ota,omitempty"`

	Type string `json:"type"`

	// login / register
	DeviceID     string `json:"device_id,omitempty"`
	Secret       string `json:"secret,omitempty"`
	FW           string `json:"fw,omitempty"`
	FactoryReset bool   `json:"factory_reset,omitempty"` // dev: re-issue secret (NVS wipe)
	Error        string `json:"error,omitempty"`
	Bound        bool   `json:"bound,omitempty"`

	// heartbeat payload
	IP      string  `json:"ip,omitempty"`
	RSSI    int     `json:"rssi,omitempty"`
	Top     float64 `json:"top,omitempty"`
	Bot     float64 `json:"bot,omitempty"`
	Playing string  `json:"playing,omitempty"`
	Uptime  int64   `json:"uptime,omitempty"`

	// cmd / rsp correlation
	ID  string `json:"id,omitempty"`
	OK  bool   `json:"ok,omitempty"`
	Cmd string `json:"cmd,omitempty"`
	Arg string `json:"arg,omitempty"`
	Out string `json:"out,omitempty"`

	// draw relay (server->device): batch of raster ops
	Ops []DrawOp `json:"ops,omitempty"`

	// bind flow
	Code string `json:"code,omitempty"`
	TTL  int    `json:"ttl,omitempty"`
	User string `json:"user,omitempty"`

	// generic device event
	Event string         `json:"event,omitempty"`
	Data  map[string]any `json:"data,omitempty"`

	// ota (server->device): fetch & apply firmware manifest
	Ver string `json:"ver,omitempty"`
	URL string `json:"url,omitempty"`

	// video file transfer (server->device): video_start, N binary frames, video_end
	// video file pull (device->server): video_pull -> video_pull_start, N binary
	// frames, video_pull_end (error set on failure)
	Name   string `json:"name,omitempty"`
	Frames int    `json:"frames,omitempty"`
	FPS    int    `json:"fps,omitempty"`

	// keystone (server->device): corner-pinch projection distortion correction
	KS *Keystone `json:"ks,omitempty"`

	// wifi provisioning (server->device): ordered AP list; device tries each
	// in sequence until one connects, reports progress via wifi_try/wifi_connected/
	// wifi_failed events
	APs []WifiAP `json:"aps,omitempty"`
}

// WifiAP = one WiFi credential entry (priority order: index 0 tried first).
type WifiAP struct {
	SSID string `json:"ssid"`
	Pass string `json:"pass,omitempty"`
}

// Keystone = corner pinch offsets, -1.0..1.0 each: >0 moves that edge inward.
// Devices without keystone support should reply with an error event.
type Keystone struct {
	Top    float64 `json:"top"`
	Bottom float64 `json:"bottom"`
	Left   float64 `json:"left"`
	Right  float64 `json:"right"`
}

// DrawOp raster primitives. Numeric fields are NOT omitempty: 0 is a valid
// coordinate/value, firmware side must not distinguish "absent" from zero.
type DrawOp struct {
	Op   string `json:"op"` // px | line | rect | circle | fill | clear | text
	X    int    `json:"x"`
	Y    int    `json:"y"`
	X0   int    `json:"x0"`
	Y0   int    `json:"y0"`
	X1   int    `json:"x1"`
	Y1   int    `json:"y1"`
	W    int    `json:"w"`
	H    int    `json:"h"`
	R    int    `json:"r"`
	V    int    `json:"v"` // 0-255 grayscale
	Text string `json:"text,omitempty"`
	Size int    `json:"size"`
	Fill bool   `json:"fill"`
}
