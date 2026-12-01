# 小米手环 10 / 10 Pro 扫雷排行榜后端（Go + SQLite WAL 内存加速版）

纯 Go 实现（零 CGO 依赖），采用 **SQLite (WAL 模式) + 内存无锁 `atomic.Pointer` 热榜缓存 + 二分增量有序索引 + 50ms 微批事务落盘**，100% 兼容手环端 `/api/*` 协议。

## 核心架构
- **数据库层**：`modernc.org/sqlite` 开启 `WAL` + `synchronous=NORMAL` + `mmap_size=256MB` + `64MB cache_size`，通过 `nickname_lower TEXT UNIQUE` 索引在数据库层硬约束昵称全局不重复。
- **读热榜（零锁）**：`GET /api/leaderboard` 走 `atomic.Pointer[[]byte]` 预序列化 Top30 JSON 缓存，无锁、零内存分配直出。
- **写成绩（微批事务）**：内存二分增量更新有序数组并即时刷新排名，通过后台 50ms / 128 条微批通道合并写入 SQLite WAL 事务，退出时自动刷盘。
- **改昵称（强一致）**：同步事务写入 SQLite 并触发 `UNIQUE` 校验，冲突直接返回 `409 NICKNAME_TAKEN`。

## 本地运行与测试
```bash
go mod tidy
go test -v -bench=. -benchmem ./...
go run .
```

## 环境变量
- `ADDR`：监听地址（默认 `127.0.0.1:8787`）
- `DB_PATH`：SQLite 数据库文件路径（默认 `./data/leaderboard.db`）
