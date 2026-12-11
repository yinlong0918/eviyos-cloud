# MQTT adapter

Existing WS API, users, bindings and SQLite remain the authority. MQTT devices use the same Hub and command REST endpoints. `device_metadata` is an additive schema migration; it stores capabilities and telemetry without secrets.

Production configuration: `/root/DO_MLP/server/run-cloud.py` loads `/root/DO_MLP/.secrets/mqtt.json` (directory 0700, file 0600) and execs the binary with the original arguments. JSON keys: `EVIYOS_MQTT_URI`, `EVIYOS_MQTT_USER`, `EVIYOS_MQTT_PASSWORD`. These can also be injected directly as environment variables. Never check this file into source control or print it. Unset URI disables MQTT; HTTP/WS still start.

Protocol and deployment evidence: `/root/DO_MLP/docs/09-mqtt-1.3.1.md`; firmware artifact metadata: document 10. MQTT heartbeat 10 s / telemetry 60 s / timeout 30 s, WS timeout remains 90 s. Subscriber failure reports `unknown`. Commands use non-retained QoS1, session and `expires_uptime`. Device replies only on completion; `ota_check` is explicitly asynchronous.

`go test -race ./...` runs WS regression; set `MQTT_TEST_BROKER` to a Mosquitto binary to run integration tests against an isolated loopback listener. For the installed CentOS Mosquitto build on this server, provide `LD_LIBRARY_PATH=/opt/mosquitto/1.6.10-1.el7/lib`. Tests use temporary databases and an isolated broker; production smoke tests are separate and must be explicitly run.

Physical devices reject simulator manifests, drawing/frame, video download and keystone with HTTP422. Real OTA continues through HTTPS binary updates using `cmd ota_check`. Per-device binary upload, hardware validation, assignment and reboot confirmation are implemented in ota.go; see document 11. User binding authorization remains unchanged; do not reassign existing devices for testing.

Backups: `/root/DO_MLP/.service-backups/mqtt-1.3.1-20261201T085821Z/`. Restore the old binary and supervisor config for service rollback; do not overwrite a live database with an old snapshot and lose new users/bindings/events.


## 1.3.3 synchronized SD playback

The console separates immediate group broadcasts from scheduled synchronous playback. Physical firmware advertises `sync_playback_v1`. `POST /api/eviyos/sync-play` accepts `{device_ids:[...],file:"09_FIRE.BIN"}`; GET `/api/eviyos/sync-play/{id}` reads progress; POST `/{id}/stop` cancels. All targets must belong to the caller. Prepare hashes each SD file and checks matching SHA256/frame count/interval before scheduling one shared start 10 seconds ahead. Session state is stored in `sync_play_sessions`; after backend restart it is shown as unknown and can be stopped/replaced. No task is automatically created for real devices.

Authenticated non-retained MQTT `time_req/time_rsp` messages carry `session,t1,t2,t3` (microseconds). The device captures local monotonic t4 on receive; eight low-RTT samples align a private playback clock, refreshed every 30 seconds. At 90 seconds without calibration the clock is stale but the local timeline continues. Sync prepare/commit/stop/status use the existing command queue and bounded JSON arguments/replies. See `/root/DO_MLP/docs/12-sync-playback-1.3.3.md`. A one-frame visual error is a hardware test target, not a guarantee from unit tests.
