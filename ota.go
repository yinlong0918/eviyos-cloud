package main

import (
	"bytes"
	"crypto/md5"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxFirmwareSize = 0x780000

var versionPattern = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

func compareVersion(a, b string) (int, error) {
	if !versionPattern.MatchString(a) || !versionPattern.MatchString(b) {
		return 0, errors.New("软件版本必须为 major.minor.patch")
	}
	aa, bb := strings.Split(a, "."), strings.Split(b, ".")
	for i := 0; i < 3; i++ {
		x, e := strconv.ParseUint(aa[i], 10, 32)
		if e != nil {
			return 0, e
		}
		y, e := strconv.ParseUint(bb[i], 10, 32)
		if e != nil {
			return 0, e
		}
		if x > y {
			return 1, nil
		}
		if x < y {
			return -1, nil
		}
	}
	return 0, nil
}

type FirmwareRelease struct {
	Filename        string `json:"filename"`
	Deleted         bool   `json:"deleted"`
	CanManage       bool   `json:"can_manage"`
	ID              string `json:"id"`
	Version         string `json:"version"`
	HardwareVersion string `json:"hardware_version"`
	HardwareProfile string `json:"hardware_profile"`
	Size            int64  `json:"size"`
	MD5             string `json:"md5"`
	SHA256          string `json:"sha256"`
	ImageSHA256     string `json:"image_sha256"`
	Notes           string `json:"notes"`
	HardwareSource  string `json:"hardware_source"`
	CreatedAt       int64  `json:"created_at"`
}
type OTATask struct {
	Kind          string `json:"kind,omitempty"`
	Progress      *int   `json:"progress,omitempty"`
	Sample        bool   `json:"sample,omitempty"`
	ActualVersion string `json:"actual_version,omitempty"`
	ID            string `json:"id"`
	DeviceID      string `json:"device_id"`
	ReleaseID     string `json:"release_id"`
	FromVersion   string `json:"from_version"`
	TargetVersion string `json:"target_version"`
	Status        string `json:"status"`
	Error         string `json:"error"`
	CreatedAt     int64  `json:"created_at"`
	UpdatedAt     int64  `json:"updated_at"`
	ExpiresAt     int64  `json:"expires_at"`
	Attempts      int    `json:"attempts"`
	BootSession   string `json:"-"`
}
type OTAService struct {
	store                 *Store
	directory, publicBase string
	legacy                *httputil.ReverseProxy
	hub                   *Hub
	mu                    sync.Mutex
	triggers              chan struct{}
}

func NewOTAService(s *Store, dir, base, legacy string) (*OTAService, error) {
	u, e := url.Parse(base)
	if e != nil || u.Scheme != "https" || u.Host == "" {
		return nil, errors.New("OTA public base must use HTTPS")
	}
	if e = os.MkdirAll(dir, 0700); e != nil {
		return nil, e
	}
	_, e = s.db.Exec(`CREATE TABLE IF NOT EXISTS firmware_releases(id TEXT PRIMARY KEY,version TEXT NOT NULL,hardware_version TEXT NOT NULL,hardware_profile TEXT NOT NULL,size INTEGER NOT NULL,md5 TEXT NOT NULL,sha256 TEXT UNIQUE NOT NULL,image_sha256 TEXT NOT NULL,notes TEXT NOT NULL,hardware_source TEXT NOT NULL,created_at INTEGER NOT NULL,created_by INTEGER NOT NULL);
 CREATE TABLE IF NOT EXISTS firmware_catalog(release_id TEXT PRIMARY KEY,filename TEXT NOT NULL DEFAULT '',deleted INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS ota_tasks(id TEXT PRIMARY KEY,device_id TEXT NOT NULL,release_id TEXT NOT NULL,from_version TEXT NOT NULL,target_version TEXT NOT NULL,status TEXT NOT NULL,error TEXT NOT NULL DEFAULT '',created_at INTEGER NOT NULL,updated_at INTEGER NOT NULL,expires_at INTEGER NOT NULL,attempts INTEGER NOT NULL DEFAULT 0,boot_session TEXT NOT NULL DEFAULT '');
 CREATE UNIQUE INDEX IF NOT EXISTS idx_ota_one_active ON ota_tasks(device_id) WHERE status IN ('pending','requested','offered','downloading','reboot_pending');
 CREATE TABLE IF NOT EXISTS ota_hw_migrations(task_id TEXT PRIMARY KEY,device_id TEXT NOT NULL,sha256 TEXT NOT NULL,expires_at INTEGER NOT NULL,consumed_at INTEGER NOT NULL DEFAULT 0);
 CREATE TABLE IF NOT EXISTS ota_batches(id TEXT PRIMARY KEY,user_id INTEGER NOT NULL,request_key TEXT NOT NULL,input_hash TEXT NOT NULL,results TEXT NOT NULL,created_at INTEGER NOT NULL,UNIQUE(user_id,request_key));
 CREATE TABLE IF NOT EXISTS ota_task_events(id INTEGER PRIMARY KEY AUTOINCREMENT,task_id TEXT NOT NULL,device_id TEXT NOT NULL,event TEXT NOT NULL,data TEXT NOT NULL,created_at INTEGER NOT NULL);`)
	if e != nil {
		return nil, e
	}
	o := &OTAService{triggers: make(chan struct{}, 4), store: s, directory: dir, publicBase: strings.TrimRight(base, "/")}
	if legacy != "" {
		l, e := url.Parse(legacy)
		if e != nil || l.Scheme != "http" || l.Host != "127.0.0.1:8084" {
			return nil, errors.New("legacy OTA upstream must be localhost:8084")
		}
		o.legacy = httputil.NewSingleHostReverseProxy(l)
	}
	return o, nil
}
func cstring(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		return string(b[:i])
	}
	return string(b)
}
func validateFirmware(data []byte, hardware, ack string) (FirmwareRelease, error) {
	f := FirmwareRelease{Size: int64(len(data)), HardwareVersion: hardware, HardwareSource: "manual"}
	if hardware == "1.0.0" {
		f.HardwareProfile = "legacy"
	} else if hardware == "2.0.0" {
		f.HardwareProfile = "tof_motor"
	} else {
		return f, errors.New("请选择硬件1.0.0或2.0.0")
	}
	if len(data) < 256 || len(data) > maxFirmwareSize || data[0] != 0xE9 || data[1] == 0 || data[1] > 16 || binary.LittleEndian.Uint16(data[12:14]) != 9 {
		return f, errors.New("不是有效的ESP32-S3应用镜像（不能上传bootloader、合并镜像或模拟JSON）")
	}
	pos := 24
	checksum := byte(0xEF)
	for i := 0; i < int(data[1]); i++ {
		if pos+8 > len(data) {
			return f, errors.New("镜像段头截断")
		}
		n := int(binary.LittleEndian.Uint32(data[pos+4 : pos+8]))
		pos += 8
		if n < 0 || n > len(data)-pos {
			return f, errors.New("镜像段长度无效")
		}
		if i == 0 {
			if n < 256 || binary.LittleEndian.Uint32(data[pos:pos+4]) != 0xABCD5432 {
				return f, errors.New("缺少应用描述信息")
			}
			f.Version = cstring(data[pos+16 : pos+48])
			if cstring(data[pos+48:pos+80]) != "eviyos_controller" {
				return f, errors.New("应用项目不是eviyos_controller")
			}
		}
		for _, v := range data[pos : pos+n] {
			checksum ^= v
		}
		pos += n
	}
	checkAt := (pos+16)/16*16 - 1
	if checkAt >= len(data) || data[checkAt] != checksum {
		return f, errors.New("镜像checksum错误")
	}
	hashAt := checkAt + 1
	if data[23] != 1 || hashAt+32 != len(data) {
		return f, errors.New("需要包含SHA256尾部的未签名应用bin")
	}
	imageSum := sha256.Sum256(data[:hashAt])
	if !bytes.Equal(imageSum[:], data[hashAt:]) {
		return f, errors.New("镜像SHA256校验失败")
	}
	f.ImageSHA256 = hex.EncodeToString(imageSum[:])
	if _, e := compareVersion(f.Version, f.Version); e != nil {
		return f, e
	}
	marker := []byte("EVIYOS-MANIFEST:")
	if start := bytes.Index(data, marker); start >= 0 {
		body := data[start+len(marker):]
		if end := bytes.IndexByte(body, 0); end >= 0 && end < 512 {
			var m struct {
				Schema          int    `json:"schema"`
				Version         string `json:"version"`
				HardwareVersion string `json:"hardware_version"`
				HardwareProfile string `json:"hardware_profile"`
			}
			if json.Unmarshal(body[:end], &m) != nil || m.Schema != 1 {
				return f, errors.New("固件内嵌清单格式或 schema 无效")
			}
			if m.Version != f.Version {
				return f, fmt.Errorf("BIN 内部版本不一致：应用版本 %s，清单版本 %s；请重新编译正确的固件", f.Version, m.Version)
			}
			if m.HardwareVersion != f.HardwareVersion || m.HardwareProfile != f.HardwareProfile {
				return f, fmt.Errorf("硬件型号不匹配：BIN 为 HW%s / %s，所选为 HW%s / %s", m.HardwareVersion, m.HardwareProfile, f.HardwareVersion, f.HardwareProfile)
			}
			f.HardwareSource = "embedded"
		} else {
			return f, errors.New("硬件清单格式错误")
		}
	} else if ack != "true" {
		return f, errors.New("旧固件缺少硬件清单，请核实编译硬件并勾选人工确认")
	}
	sum := sha256.Sum256(data)
	f.SHA256 = hex.EncodeToString(sum[:])
	m := md5.Sum(data)
	f.MD5 = hex.EncodeToString(m[:])
	return f, nil
}
func scanRelease(row interface{ Scan(...any) error }) (FirmwareRelease, error) {
	var f FirmwareRelease
	e := row.Scan(&f.ID, &f.Version, &f.HardwareVersion, &f.HardwareProfile, &f.Size, &f.MD5, &f.SHA256, &f.ImageSHA256, &f.Notes, &f.HardwareSource, &f.CreatedAt, &f.Filename, &f.Deleted)
	return f, e
}

const releaseColumns = "id,version,hardware_version,hardware_profile,size,md5,sha256,image_sha256,notes,hardware_source,created_at,COALESCE((SELECT filename FROM firmware_catalog WHERE release_id=firmware_releases.id),''),COALESCE((SELECT deleted FROM firmware_catalog WHERE release_id=firmware_releases.id),0)"

func (o *OTAService) release(id string) (FirmwareRelease, error) {
	return scanRelease(o.store.db.QueryRow("SELECT "+releaseColumns+" FROM firmware_releases WHERE id=?", id))
}
func (o *OTAService) releases() ([]FirmwareRelease, error) {
	rows, e := o.store.db.Query("SELECT " + releaseColumns + " FROM firmware_releases WHERE id NOT IN (SELECT release_id FROM firmware_catalog WHERE deleted=1) ORDER BY created_at DESC,id DESC")
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	list := []FirmwareRelease{}
	for rows.Next() {
		f, e := scanRelease(rows)
		if e != nil {
			return nil, e
		}
		list = append(list, f)
	}
	return list, rows.Err()
}
func (o *OTAService) saveRelease(data []byte, f FirmwareRelease, uid int64) (FirmwareRelease, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.saveReleaseLocked(data, f, uid)
}
func (o *OTAService) saveReleaseLocked(data []byte, f FirmwareRelease, uid int64, replaceIDs ...string) (FirmwareRelease, error) {
	var existing string
	if o.store.db.QueryRow("SELECT id FROM firmware_releases WHERE sha256=?", f.SHA256).Scan(&existing) == nil {
		f, e := o.release(existing)
		if e == nil && f.Deleted {
			var owner int64
			o.store.db.QueryRow("SELECT created_by FROM firmware_releases WHERE id=?", existing).Scan(&owner)
			if owner != uid {
				return f, errors.New("该文件由其他用户管理")
			}
			_, e = o.store.db.Exec("UPDATE firmware_catalog SET deleted=0 WHERE release_id=?", existing)
			f.Deleted = false
		}
		return f, e
	}
	f.ID = "f" + randHex(12)
	f.CreatedAt = time.Now().Unix()
	path := filepath.Join(o.directory, f.ID+".bin")
	temp, e := os.CreateTemp(o.directory, ".upload-")
	if e != nil {
		return f, e
	}
	name := temp.Name()
	defer os.Remove(name)
	if _, e = temp.Write(data); e == nil {
		e = temp.Sync()
	}
	closeErr := temp.Close()
	if e == nil {
		e = closeErr
	}
	if e != nil {
		return f, e
	}
	if e = os.Rename(name, path); e != nil {
		return f, e
	}
	tx, e := o.store.db.Begin()
	if e != nil {
		os.Remove(path)
		return f, e
	}
	defer tx.Rollback()
	_, e = tx.Exec(`INSERT INTO firmware_releases(id,version,hardware_version,hardware_profile,size,md5,sha256,image_sha256,notes,hardware_source,created_at,created_by) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, f.ID, f.Version, f.HardwareVersion, f.HardwareProfile, f.Size, f.MD5, f.SHA256, f.ImageSHA256, f.Notes, f.HardwareSource, f.CreatedAt, uid)
	if e == nil {
		_, e = tx.Exec("INSERT INTO firmware_catalog(release_id,filename) VALUES(?,?)", f.ID, f.Filename)
	}
	if e == nil && len(replaceIDs) > 0 && replaceIDs[0] != "" {
		_, e = tx.Exec("INSERT INTO firmware_catalog(release_id,deleted) VALUES(?,1) ON CONFLICT(release_id) DO UPDATE SET deleted=1", replaceIDs[0])
	}
	if e == nil {
		e = tx.Commit()
	}
	if e != nil {
		os.Remove(path)
	}
	return f, e
}
func (a *API) handleOTAFirmwares(w http.ResponseWriter, r *http.Request) {
	uid, _, ok := a.auth(r)
	if !ok {
		writeErr(w, 401, "请先登录")
		return
	}
	if a.ota == nil {
		writeErr(w, 503, "OTA service unavailable")
		return
	}
	if r.Method == "GET" {
		list, e := a.ota.releases()
		if e != nil {
			writeErr(w, 500, "读取固件失败")
			return
		}
		for i := range list {
			var owner int64
			a.store.db.QueryRow("SELECT created_by FROM firmware_releases WHERE id=?", list[i].ID).Scan(&owner)
			list[i].CanManage = owner == uid
		}
		writeJSON(w, 200, map[string]any{"ok": true, "firmwares": list})
		return
	}
	if r.Method != "POST" {
		writeErr(w, 405, "GET or POST required")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxFirmwareSize+(1<<20))
	if e := r.ParseMultipartForm(1 << 20); e != nil {
		writeErr(w, 400, "文件过大或上传格式错误")
		return
	}
	defer r.MultipartForm.RemoveAll()
	file, header, e := r.FormFile("file")
	if e != nil {
		writeErr(w, 400, "请选择应用.bin文件")
		return
	}
	defer file.Close()
	data, e := io.ReadAll(io.LimitReader(file, maxFirmwareSize+1))
	if e != nil {
		writeErr(w, 400, "读取上传失败")
		return
	}
	f, e := validateFirmware(data, r.FormValue("hardware_version"), r.FormValue("confirm_hardware"))
	if e != nil {
		writeErr(w, 400, e.Error())
		return
	}
	if expected := strings.TrimSpace(r.FormValue("expected_md5")); expected != "" && !strings.EqualFold(expected, f.MD5) {
		writeErr(w, 400, "上传文件 MD5 与本地声明不一致，请重新选择文件上传")
		return
	}
	f.Filename = filepath.Base(strings.ReplaceAll(header.Filename, "\\", "/"))
	if len(f.Filename) > 255 {
		writeErr(w, 400, "文件名过长")
		return
	}
	expected := strings.TrimSpace(r.FormValue("version"))
	if expected != "" && expected != f.Version {
		writeErr(w, 400, "输入版本号与 BIN 内嵌版本不一致，实际为 "+f.Version)
		return
	}
	f.Notes = r.FormValue("notes")
	if len(f.Notes) > 2000 {
		writeErr(w, 400, "说明最多2000字节")
		return
	}
	replaceID := r.FormValue("replace_id")
	a.ota.mu.Lock()
	if replaceID != "" {
		var owner int64
		old, err := a.ota.release(replaceID)
		a.store.db.QueryRow("SELECT created_by FROM firmware_releases WHERE id=?", replaceID).Scan(&owner)
		if err != nil || old.Deleted || owner != uid {
			a.ota.mu.Unlock()
			writeErr(w, 403, "只能替换自己上传的可用固件")
			return
		}
		if old.SHA256 == f.SHA256 {
			a.ota.mu.Unlock()
			writeErr(w, 400, "替换文件与原文件相同")
			return
		}
		var duplicate string
		if a.store.db.QueryRow("SELECT id FROM firmware_releases WHERE sha256=?", f.SHA256).Scan(&duplicate) == nil {
			a.ota.mu.Unlock()
			writeErr(w, 409, "替换文件已在固件库中，请直接选择该固件")
			return
		}
	}
	f, e = a.ota.saveReleaseLocked(data, f, uid, replaceID)
	a.ota.mu.Unlock()
	if e != nil {
		writeErr(w, 500, "保存固件失败")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "firmware": f})
}

const taskColumns = "id,device_id,release_id,from_version,target_version,status,error,created_at,updated_at,expires_at,attempts,boot_session"

func scanTask(row interface{ Scan(...any) error }) (OTATask, error) {
	var t OTATask
	e := row.Scan(&t.ID, &t.DeviceID, &t.ReleaseID, &t.FromVersion, &t.TargetVersion, &t.Status, &t.Error, &t.CreatedAt, &t.UpdatedAt, &t.ExpiresAt, &t.Attempts, &t.BootSession)
	return t, e
}
func (o *OTAService) activeTask(id string) (OTATask, error) {
	return scanTask(o.store.db.QueryRow("SELECT "+taskColumns+" FROM ota_tasks WHERE device_id=? AND status IN ('pending','requested','offered','downloading','reboot_pending') ORDER BY created_at DESC LIMIT 1", id))
}
func (o *OTAService) tasks(id string) ([]OTATask, error) {
	rows, e := o.store.db.Query("SELECT "+taskColumns+" FROM ota_tasks WHERE device_id=? ORDER BY created_at DESC LIMIT 30", id)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	list := []OTATask{}
	for rows.Next() {
		t, e := scanTask(rows)
		if e != nil {
			return nil, e
		}
		list = append(list, t)
	}
	return list, rows.Err()
}
func (o *OTAService) validateTask(id, releaseID string) (string, error) {
	f, e := o.release(releaseID)
	if e != nil || f.Deleted {
		return "", errors.New("固件不存在或已删除")
	}
	meta := o.store.metadata(id)
	if meta.Simulated || meta.Transport != "mqtt" {
		return "", errors.New("只支持已登记的真实MQTT设备")
	}
	if f.HardwareVersion != meta.HardwareVersion || f.HardwareProfile != meta.HardwareProfile {
		return "", errors.New("固件硬件型号与设备不兼容")
	}
	var version string
	if e = o.store.db.QueryRow("SELECT fw FROM devices WHERE device_id=?", id).Scan(&version); e != nil {
		return "", e
	}
	cmp, e := compareVersion(f.Version, version)
	if e != nil || cmp <= 0 {
		return "", errors.New("目标版本必须高于当前版本，同版本和降级被拒绝")
	}
	if o.hub != nil && o.hub.media != nil && o.hub.media.busy(id) {
		return "", errors.New("视频下载进行中")
	}
	return version, nil
}
func (o *OTAService) createTask(id, releaseID, session string) (OTATask, error) {
	version, e := o.validateTask(id, releaseID)
	if e != nil {
		return OTATask{}, e
	}
	f, e := o.release(releaseID)
	if e != nil {
		return OTATask{}, e
	}

	now := time.Now().Unix()
	o.expire(id)
	t := OTATask{ID: "o" + randHex(12), DeviceID: id, ReleaseID: releaseID, FromVersion: version, TargetVersion: f.Version, Status: "pending", CreatedAt: now, UpdatedAt: now, ExpiresAt: now + 86400, BootSession: session}
	_, e = o.store.db.Exec("INSERT INTO ota_tasks("+taskColumns+") VALUES(?,?,?,?,?,?,?,?,?,?,?,?)", t.ID, t.DeviceID, t.ReleaseID, t.FromVersion, t.TargetVersion, t.Status, "", t.CreatedAt, t.UpdatedAt, t.ExpiresAt, 0, t.BootSession)
	if e != nil {
		return OTATask{}, errors.New("该设备已有进行中的升级任务")
	}
	o.audit(t, "created", `{}`)
	return t, nil
}
func (o *OTAService) audit(t OTATask, event, data string) {
	if _, e := o.store.db.Exec("INSERT INTO ota_task_events(task_id,device_id,event,data,created_at) VALUES(?,?,?,?,?)", t.ID, t.DeviceID, event, data, time.Now().Unix()); e != nil {
		log.Printf("[ota] audit write failed: %v", e)
	}
}
func (o *OTAService) expire(id string) {
	now := time.Now().Unix()
	_, e := o.store.db.Exec("UPDATE ota_tasks SET status='failed',error='任务过期',updated_at=? WHERE device_id=? AND expires_at<? AND status IN ('pending','requested','offered','downloading','reboot_pending')", now, id, now)
	if e != nil {
		log.Printf("[ota] expire failed: %v", e)
	}
}
func (a *API) handleDeviceOTA(w http.ResponseWriter, r *http.Request, id, action string) {
	if a.ota == nil {
		writeErr(w, 503, "OTA service unavailable")
		return
	}
	if r.Method == "GET" {
		tasks, e := a.ota.tasks(id)
		if a.simOTA != nil {
			tasks = append(tasks, a.simOTA.history(id)...)
		}
		if e != nil {
			writeErr(w, 500, "读取任务失败")
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "tasks": tasks})
		return
	}
	if r.Method != "POST" {
		writeErr(w, 405, "GET or POST required")
		return
	}
	var in struct {
		ReleaseID string `json:"release_id"`
		Version   string `json:"version"`
		TaskID    string `json:"task_id"`
	}
	if json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(&in) != nil {
		writeErr(w, 400, "请求格式错误")
		return
	}
	if action == "ota-cancel" {
		result, e := a.store.db.Exec("UPDATE ota_tasks SET status='cancelled',updated_at=? WHERE id=? AND device_id=? AND status='pending'", time.Now().Unix(), in.TaskID, id)
		if e != nil {
			writeErr(w, 500, "取消失败")
			return
		}
		n, _ := result.RowsAffected()
		if n == 0 {
			writeErr(w, 409, "只能取消尚未下发的任务；已下发不能中断设备写入")
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true})
		return
	}
	a.hub.mu.RLock()
	session := ""
	if d := a.hub.devs[id]; d != nil {
		session = d.session
	}
	a.hub.mu.RUnlock()
	a.ota.mu.Lock()
	releaseID, e := a.ota.resolveRelease(id, in.Version, in.ReleaseID)
	if e != nil {
		a.ota.mu.Unlock()
		writeErr(w, 409, e.Error())
		return
	}
	task, e := a.ota.createTask(id, releaseID, session)
	a.ota.mu.Unlock()
	if e != nil {
		writeErr(w, 409, e.Error())
		return
	}
	go a.ota.trigger(id)
	writeJSON(w, 200, map[string]any{"ok": true, "task": task})
}
func (o *OTAService) trigger(id string) {
	if o.triggers != nil {
		o.triggers <- struct{}{}
		defer func() { <-o.triggers }()
	}
	if o.hub != nil && o.hub.media != nil && o.hub.media.busy(id) {
		return
	}
	if o.hub == nil || !o.hub.Online(id) {
		return
	}
	o.expire(id)
	t, e := o.activeTask(id)
	if e != nil || t.Status != "pending" {
		return
	}
	now := time.Now().Unix()
	result, e := o.store.db.Exec("UPDATE ota_tasks SET status='requested',error='',attempts=attempts+1,updated_at=? WHERE id=? AND status='pending' AND attempts<3", now, t.ID)
	if e != nil {
		return
	}
	n, _ := result.RowsAffected()
	if n == 0 {
		return
	}
	commandID := t.ID + "-" + randHex(3)
	reply, e := o.hub.sendCmdID(id, "ota_check", "", commandID)
	if e != nil || !reply.OK {
		reason := "设备拒绝升级检查"
		if e != nil {
			reason = e.Error()
		} else if reply.Out != "" {
			reason = reply.Out
		}
		_, err := o.store.db.Exec("UPDATE ota_tasks SET status=CASE WHEN attempts>=3 THEN 'failed' ELSE 'pending' END,error=?,updated_at=? WHERE id=? AND status='requested'", reason, time.Now().Unix(), t.ID)
		if err != nil {
			log.Printf("[ota] trigger result failed: %v", err)
		}
	}
}
func (o *OTAService) OnLogin(id, version, hw, profile, session string) {
	o.expire(id)
	t, e := o.activeTask(id)
	if e != nil {
		return
	}
	f, e := o.release(t.ReleaseID)
	if e != nil {
		return
	}
	if version == t.TargetVersion && hw == f.HardwareVersion && profile == f.HardwareProfile && session != t.BootSession {
		_, e = o.store.db.Exec("UPDATE ota_tasks SET status='succeeded',error='',updated_at=? WHERE id=? AND status IN ('requested','offered','downloading','reboot_pending')", time.Now().Unix(), t.ID)
		if e != nil {
			log.Printf("[ota] confirm failed: %v", e)
		} else {
			_, _ = o.store.db.Exec("UPDATE ota_hw_migrations SET consumed_at=? WHERE task_id=? AND consumed_at=0", time.Now().Unix(), t.ID)
			o.audit(t, "confirmed_running_version", `{"version":"`+version+`"}`)
		}
		return
	}
	if t.Status == "requested" && time.Now().Unix()-t.UpdatedAt > 90 {
		_, _ = o.store.db.Exec("UPDATE ota_tasks SET status='failed',error='设备未领取固件，请检查设备日志',updated_at=? WHERE id=? AND status='requested'", time.Now().Unix(), t.ID)
	}
	go o.trigger(id)
}
func (o *OTAService) RecordEvent(device, event string, data map[string]any) {
	raw, _ := json.Marshal(data)
	key, _ := data["task_id"].(string)
	if key == "" {
		key, _ = data["id"].(string)
	}
	key = strings.Split(key, "-")[0]
	if key == "" {
		return
	}
	t, e := scanTask(o.store.db.QueryRow("SELECT "+taskColumns+" FROM ota_tasks WHERE id=? AND device_id=?", key, device))
	if e != nil {
		return
	}
	o.audit(t, event, string(raw))
	out, _ := data["out"].(string)
	status := ""
	reason := ""
	if strings.Contains(out, "OTASTATUS failed") {
		status = "failed"
		reason = out
	} else if strings.Contains(out, "OTASTATUS done") || strings.Contains(out, "OTASTATUS writing") {
		status = "reboot_pending"
	} else if strings.Contains(out, "OTASTATUS downloading") || strings.Contains(out, "OTASTATUS progress") {
		status = "downloading"
	}
	if status != "" {
		_, e = o.store.db.Exec("UPDATE ota_tasks SET status=?,error=?,updated_at=? WHERE id=? AND status IN ('requested','offered','downloading','reboot_pending')", status, reason, time.Now().Unix(), t.ID)
		if e != nil {
			log.Printf("[ota] progress failed: %v", e)
		}
	}
}
func (o *OTAService) noUpdate(w http.ResponseWriter, message string) {
	writeJSON(w, 200, map[string]any{"code": 1, "data": nil, "message": message})
}
func (o *OTAService) latest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.URL.RawQuery == "" {
		o.latestCatalog(w)
		return
	}
	id := r.URL.Query().Get("device_id")
	if !physicalID.MatchString(id) {
		if o.legacy != nil {
			o.legacy.ServeHTTP(w, r)
		} else {
			o.noUpdate(w, "no device task")
		}
		return
	}
	o.expire(id)
	t, e := o.activeTask(id)
	if e != nil {
		o.noUpdate(w, "no assigned firmware")
		return
	}
	f, e := o.release(t.ReleaseID)
	if e != nil {
		o.noUpdate(w, "firmware unavailable")
		return
	}
	current := r.URL.Query().Get("current_version")
	hw := r.URL.Query().Get("hardware_version")
	profile := r.URL.Query().Get("hardware_profile")
	cmp, e := compareVersion(f.Version, current)
	migration := o.migrationAllowed(t, f, id, current, hw, profile)
	if e != nil || cmp <= 0 || ((hw != f.HardwareVersion || profile != f.HardwareProfile) && !migration) {
		o.noUpdate(w, "version or hardware incompatible")
		return
	}
	if _, e = os.Stat(filepath.Join(o.directory, f.ID+".bin")); e != nil {
		o.noUpdate(w, "firmware file unavailable")
		return
	}
	_, e = o.store.db.Exec("UPDATE ota_tasks SET status='offered',updated_at=? WHERE id=? AND status IN ('pending','requested')", time.Now().Unix(), t.ID)
	if e != nil {
		writeErr(w, 500, "task persistence failed")
		return
	}
	writeJSON(w, 200, map[string]any{"code": 0, "data": map[string]any{"task_id": t.ID, "version": f.Version, "download_url": o.publicBase + "/ota/firmware/" + f.ID + ".bin", "hardware_version": compatibleHW(migration, hw, f.HardwareVersion), "hardware_profile": compatibleHW(migration, profile, f.HardwareProfile), "target_hardware_version": f.HardwareVersion, "target_hardware_profile": f.HardwareProfile, "size": f.Size, "md5": f.MD5, "sha256": f.SHA256, "image_sha256": f.ImageSHA256}})
}
func (o *OTAService) download(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/ota/firmware/"), ".bin")
	if !regexp.MustCompile(`^f[0-9a-f]{24}$`).MatchString(id) {
		http.NotFound(w, r)
		return
	}
	f, e := o.release(id)
	if e != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="eviyos_%s_hw%s.bin"`, f.Version, f.HardwareVersion))
	http.ServeFile(w, r, filepath.Join(o.directory, id+".bin"))
}
func (o *OTAService) report(w http.ResponseWriter, r *http.Request) {
	body, e := io.ReadAll(io.LimitReader(r.Body, 4097))
	if e != nil || len(body) > 4096 {
		writeErr(w, 400, "invalid report")
		return
	}
	var report map[string]any
	if json.Unmarshal(body, &report) != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	id, _ := report["device_id"].(string)
	if !physicalID.MatchString(id) {
		if o.legacy != nil {
			r.Body = io.NopCloser(bytes.NewReader(body))
			o.legacy.ServeHTTP(w, r)
		} else {
			writeJSON(w, 200, map[string]any{"code": 0})
		}
		return
	}
	if t, e := o.activeTask(id); e == nil {
		o.audit(t, "http_report_unconfirmed", string(body))
	}
	// Unauthenticated HTTP reports are evidence only. Authenticated MQTT reboot login confirms success.
	writeJSON(w, 200, map[string]any{"code": 0, "message": "recorded; waiting for authenticated running version"})
}
