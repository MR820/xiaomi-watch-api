# Xiaomi Watch / Band 扫雷全网在线排行榜后端 API

适配小米手环 10 / 10 Pro 扫雷快应用的零外部依赖高性能 Node.js 后端服务（域名：`api-watch.seqandchem.com`）。

## 特性
- **唯一设备号绑定 & 全局不重复昵称**：大小写不敏感查重，冲突返回 `409 NICKNAME_TAKEN`。
- **极致性能**：分维度增量有序索引 + Top30 预序列化 `Buffer` 缓存 + 异步防抖原子落盘。

## 接口一览
- `GET /api/health` — 健康检查
- `GET /api/player/:deviceId` — 查询玩家档案与全网排名
- `POST /api/player/nickname` — 绑定/修改唯一昵称 `{ deviceId, nickname, deviceModel }`
- `POST /api/score` — 上报通关成绩 `{ deviceId, difficulty, timeSeconds, deviceModel }`
- `GET /api/leaderboard?scope=total|easy|medium|hard&deviceId=...&limit=30` — 获取全网排行榜

## 启动与部署
```bash
npm start
# 或在服务器上部署：参见 deploy/ 目录下的 systemd 与 Nginx 配置
```
