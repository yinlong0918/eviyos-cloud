# eviyos-cloud 部署说明

- 源码：`/root/DO_MLP/server/`（Go 1.26，`go build -o eviyos-cloud .`）
- 二进制：`/root/DO_MLP/server/eviyos-cloud`
- 数据：`/root/DO_MLP/server/data/eviyos.db`（SQLite, WAL）
- 进程：supervisord program `eviyos-cloud`
  （conf `/etc/supervisor/conf.d/eviyos-cloud.conf`，
  日志 `/var/log/supervisor/eviyos-cloud.log`）
- 监听：`:6030`（HTTP+WS 共端口）
- 管理命令：`supervisorctl status|restart eviyos-cloud`
- 冒烟测试：`python3 /root/DO_MLP/server/sim_device.py`
- 页面：`http://157.90.157.171:6030/`（控制台）、`/sim`（模拟器）

源码属主在本地仓库 `DO_MLP/eviyos-cloud/`；改完 scp 上服务器 rebuild。
