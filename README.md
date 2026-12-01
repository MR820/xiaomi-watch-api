# 小米手表 / 手环 10 / 10 Pro 游戏排行榜后端（Go + SQLite WAL 内存加速版）

纯 Go 实现（零 CGO 依赖），采用 **SQLite (WAL 模式) + 内存无锁 `atomic.Pointer` 热榜缓存 + 二分增量有序索引 + 50ms 微批事务落盘**，同时兼容 **扫雷（`/api/*`）** 与 **坦克大战（`/api/tank/*`）** 世界积分排行榜，并共享统一的设备账号、唯一昵称（30 天冷却）与 8 位账号继承码体系。

## 核心架构
- **数据库层**：`modernc.org/sqlite` 开启 `WAL` + `synchronous=NORMAL` + `mmap_size=256MB` + `64MB cache_size`，`players` + `device_bindings` 表维护统一账号，`tank_stats` 表独立存储坦克大战战绩，零污染扫雷榜单。
- **读热榜（零锁）**：`GET /api/leaderboard` 与 `GET /api/tank/leaderboard` 均走 `atomic.Pointer[[]byte]` 预序列化 Top30 JSON 缓存，无锁、零内存分配直出。
- **写成绩（微批事务）**：内存二分增量更新有序数组并即时刷新排名，通过后台 50ms / 128 条微批通道合并写入 SQLite WAL 事务，退出时自动刷盘。
- **改昵称（强一致）**：同步事务写入 SQLite 并触发 `UNIQUE` 校验，冲突直接返回 `409 NICKNAME_TAKEN`，30 天冷却期返回 `429 NICKNAME_COOLDOWN`。

## 接口一览

### 通用与扫雷（100% 向后兼容）
- `GET /api/health` — 健康检查
- `GET /api/leaderboard?scope=total|easy|medium|hard&deviceId=...&limit=30` — 扫雷全网排行榜
- `GET /api/player/:deviceId` — 查询扫雷玩家档案与排名
- `POST /api/score` — 上报扫雷成绩 `{ deviceId, difficulty, timeSeconds, deviceModel }`
- `POST /api/player/nickname` — 绑定/修改全局唯一昵称
- `POST /api/account/recovery-code` — 获取/轮换 8 位账号继承码
- `POST /api/account/recover` — 新设备使用继承码找回账号

### 坦克大战世界积分榜
- `GET /api/tank/leaderboard?scope=best|total&deviceId=...&limit=30` — 坦克大战单局最高分 / 累计总分双榜
- `GET /api/tank/player/:deviceId` — 查询坦克大战玩家战绩与双榜排名
- `POST /api/tank/score` — 上报坦克大战战绩 `{ deviceId, nickname?, deviceModel?, score, wave, kills }`（内置波次/击杀防刷校验）
- `POST /api/tank/nickname` — 修改坦克大战玩家昵称（与全局账号共享唯一性及 30 天冷却）

## 本地运行与测试
```bash
go mod tidy
go test -v -bench=. -benchmem ./...
go run .
```

## 环境变量
- `ADDR`：监听地址（默认 `127.0.0.1:8787`）
- `DB_PATH`：SQLite 数据库文件路径（默认 `./data/leaderboard.db`）
