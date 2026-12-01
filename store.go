package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

const (
	nicknameMinLen   = 2
	nicknameMaxLen   = 12
	nicknameCooldown = 30 * 24 * time.Hour

	recoveryCodeLen       = 8
	recoveryAlphabet      = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789" // 32 字符，去除易混淆的 0/O/1/I
	maxRecoveryFailCount  = 5
	recoveryLockDuration  = 15 * time.Minute
)

var (
	nicknameRegex = regexp.MustCompile(`^[\p{Han}A-Za-z0-9_-]+$`)
	validScopes   = []string{"total", "easy", "medium", "hard"}
)

type DiffMap struct {
	Easy   int `json:"easy"`
	Medium int `json:"medium"`
	Hard   int `json:"hard"`
}

type Player struct {
	DeviceID          string  `json:"deviceId"`
	Nickname          string  `json:"nickname"`
	NicknameUpdatedAt int64   `json:"nicknameUpdatedAt"`
	RecoveryCode      string  `json:"recoveryCode,omitempty"`
	DeviceModel       string  `json:"deviceModel"`
	TotalScore        int     `json:"totalScore"`
	Wins              int     `json:"wins"`
	BestScores        DiffMap `json:"bestScores"`
	BestTimes         DiffMap `json:"bestTimes"`
	UpdatedAt         int64   `json:"updatedAt"`
}

func (p *Player) clone() Player {
	return *p
}

func (p *Player) scoreFor(scope string) int {
	switch scope {
	case "easy":
		return p.BestScores.Easy
	case "medium":
		return p.BestScores.Medium
	case "hard":
		return p.BestScores.Hard
	default:
		return p.TotalScore
	}
}

func (p *Player) timeFor(scope string) int {
	switch scope {
	case "easy":
		return p.BestTimes.Easy
	case "medium":
		return p.BestTimes.Medium
	case "hard":
		return p.BestTimes.Hard
	default:
		return 0
	}
}

type LeaderboardItem struct {
	Rank        int    `json:"rank"`
	DeviceID    string `json:"deviceId"`
	Nickname    string `json:"nickname"`
	DeviceModel string `json:"deviceModel"`
	Score       int    `json:"score"`
	BestTime    int    `json:"bestTime"`
	Wins        int    `json:"wins"`
}

type MeInfo struct {
	Rank     int    `json:"rank"`
	DeviceID string `json:"deviceId"`
	Nickname string `json:"nickname"`
	Score    int    `json:"score"`
	BestTime int    `json:"bestTime"`
	Wins     int    `json:"wins"`
}

type LeaderboardResponse struct {
	OK           bool              `json:"ok"`
	Scope        string            `json:"scope"`
	TotalPlayers int               `json:"totalPlayers"`
	Items        []LeaderboardItem `json:"items"`
	Me           *MeInfo           `json:"me"`
}

type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	return e.Message
}

type scopeState struct {
	sorted     []*Player
	rankMap    map[string]int
	top30Items []LeaderboardItem
	top30JSON  atomic.Pointer[[]byte]
}

type failState struct {
	count       int
	lockedUntil int64
}

type Store struct {
	db             *sql.DB
	mu             sync.RWMutex
	players        map[string]*Player   // accountId -> Player
	deviceBindings map[string]string    // physical deviceId -> accountId
	nickIndex      map[string]string    // lower(nickname) -> accountId
	recoveryIndex  map[string]string    // recoveryCode -> accountId
	recoveryFails  map[string]failState // deviceId -> brute-force protection
	scopes         map[string]*scopeState
	tankStats      map[string]*TankStats
	tankScopes     map[string]*tankScopeState

	dirtyMu        sync.Mutex
	dirtyQueue     map[string]Player
	dirtyTankQueue map[string]TankStats
	flushCh        chan struct{}
	stopCh         chan struct{}
	wg             sync.WaitGroup
}

func NormalizeNickname(raw string) string {
	return strings.TrimSpace(raw)
}

func NormalizeKey(raw string) string {
	return strings.ToLower(strings.TrimSpace(raw))
}

func NormalizeRecoveryCode(raw string) string {
	s := strings.ToUpper(strings.TrimSpace(raw))
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, " ", "")
	return s
}

func generateRecoveryCode() (string, error) {
	buf := make([]byte, recoveryCodeLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	out := make([]byte, recoveryCodeLen)
	for i := 0; i < recoveryCodeLen; i++ {
		out[i] = recoveryAlphabet[int(buf[i])%len(recoveryAlphabet)]
	}
	return string(out), nil
}

func ValidateNickname(raw string) (string, *APIError) {
	nick := NormalizeNickname(raw)
	n := utf8.RuneCountInString(nick)
	if n < nicknameMinLen || n > nicknameMaxLen {
		return "", &APIError{
			Status:  400,
			Code:    "INVALID_NICKNAME_LENGTH",
			Message: fmt.Sprintf("昵称长度需在 %d-%d 个字符之间", nicknameMinLen, nicknameMaxLen),
		}
	}
	if !nicknameRegex.MatchString(nick) {
		return "", &APIError{
			Status:  400,
			Code:    "INVALID_NICKNAME_CHARS",
			Message: "昵称仅支持中文、字母、数字、下划线和连字符",
		}
	}
	return nick, nil
}

func CalculateScore(difficulty string, timeSeconds int) int {
	base := 100
	par := 60
	factor := 1.5
	switch difficulty {
	case "medium":
		base = 250
		par = 150
		factor = 2.0
	case "hard":
		base = 500
		par = 260
		factor = 3.0
	}
	sec := timeSeconds
	if sec < 1 {
		sec = 1
	} else if sec > 3600 {
		sec = 3600
	}
	bonus := int(math.Round(float64(par-sec) * factor))
	if bonus < 0 {
		bonus = 0
	}
	return base + bonus
}

func comparePlayers(scope string, a, b *Player) int {
	if scope == "total" {
		if b.TotalScore != a.TotalScore {
			if b.TotalScore > a.TotalScore {
				return 1
			}
			return -1
		}
		if b.Wins != a.Wins {
			if b.Wins > a.Wins {
				return 1
			}
			return -1
		}
		return strings.Compare(a.DeviceID, b.DeviceID)
	}
	bs := b.scoreFor(scope)
	as := a.scoreFor(scope)
	if bs != as {
		if bs > as {
			return 1
		}
		return -1
	}
	at := a.timeFor(scope)
	if at == 0 {
		at = 999999
	}
	bt := b.timeFor(scope)
	if bt == 0 {
		bt = 999999
	}
	if at != bt {
		if at < bt {
			return -1
		}
		return 1
	}
	return strings.Compare(a.DeviceID, b.DeviceID)
}

func isEligible(scope string, p *Player) bool {
	if p == nil || p.Nickname == "" {
		return false
	}
	return p.scoreFor(scope) > 0
}

func OpenStore(dbPath string) (*Store, error) {
	if dbPath != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(dbPath), 0o755); err != nil {
			return nil, err
		}
	}

	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	pragmas := []string{
		"PRAGMA journal_mode = WAL;",
		"PRAGMA synchronous = NORMAL;",
		"PRAGMA busy_timeout = 5000;",
		"PRAGMA cache_size = -64000;",
		"PRAGMA temp_store = MEMORY;",
		"PRAGMA mmap_size = 268435456;",
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			db.Close()
			return nil, fmt.Errorf("pragma %q failed: %w", p, err)
		}
	}

	schema := `
	CREATE TABLE IF NOT EXISTS players (
		device_id           TEXT PRIMARY KEY,
		nickname            TEXT NOT NULL DEFAULT '',
		nickname_lower      TEXT UNIQUE,
		nickname_updated_at INTEGER NOT NULL DEFAULT 0,
		recovery_code       TEXT UNIQUE,
		device_model        TEXT NOT NULL DEFAULT 'Xiaomi Band 10',
		total_score         INTEGER NOT NULL DEFAULT 0,
		wins                INTEGER NOT NULL DEFAULT 0,
		best_easy           INTEGER NOT NULL DEFAULT 0,
		best_medium         INTEGER NOT NULL DEFAULT 0,
		best_hard           INTEGER NOT NULL DEFAULT 0,
		time_easy           INTEGER NOT NULL DEFAULT 0,
		time_medium         INTEGER NOT NULL DEFAULT 0,
		time_hard           INTEGER NOT NULL DEFAULT 0,
		updated_at          INTEGER NOT NULL
	);
	CREATE TABLE IF NOT EXISTS device_bindings (
		device_id  TEXT PRIMARY KEY,
		account_id TEXT NOT NULL,
		bound_at   INTEGER NOT NULL
	);`
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	_, _ = db.Exec(`ALTER TABLE players ADD COLUMN nickname_updated_at INTEGER NOT NULL DEFAULT 0;`)
	_, _ = db.Exec(`ALTER TABLE players ADD COLUMN recovery_code TEXT;`)
	_, _ = db.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS idx_players_recovery_code ON players(recovery_code) WHERE recovery_code IS NOT NULL;`)

	s := &Store{
		db:             db,
		players:        make(map[string]*Player, 1024),
		deviceBindings: make(map[string]string, 1024),
		nickIndex:      make(map[string]string, 1024),
		recoveryIndex:  make(map[string]string, 1024),
		recoveryFails:  make(map[string]failState, 128),
		scopes:         make(map[string]*scopeState, 4),
		tankStats:      make(map[string]*TankStats, 1024),
		tankScopes:     make(map[string]*tankScopeState, 2),
		dirtyQueue:     make(map[string]Player, 256),
		dirtyTankQueue: make(map[string]TankStats, 256),
		flushCh:        make(chan struct{}, 1),
		stopCh:         make(chan struct{}),
	}
	for _, sc := range validScopes {
		s.scopes[sc] = &scopeState{
			rankMap: make(map[string]int, 1024),
		}
	}
	for _, sc := range validTankScopes {
		s.tankScopes[sc] = &tankScopeState{
			rankMap: make(map[string]int, 1024),
		}
	}

	if err := s.initTankSchema(); err != nil {
		db.Close()
		return nil, err
	}

	if err := s.loadAllFromSQLite(); err != nil {
		db.Close()
		return nil, err
	}

	s.wg.Add(1)
	go s.batchFlushLoop()
	return s, nil
}

func (s *Store) loadAllFromSQLite() error {
	rows, err := s.db.Query(`
		SELECT device_id, nickname, nickname_updated_at, COALESCE(recovery_code, ''),
		       device_model, total_score, wins,
		       best_easy, best_medium, best_hard,
		       time_easy, time_medium, time_hard, updated_at
		FROM players
	`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		p := &Player{}
		if err := rows.Scan(
			&p.DeviceID, &p.Nickname, &p.NicknameUpdatedAt, &p.RecoveryCode,
			&p.DeviceModel, &p.TotalScore, &p.Wins,
			&p.BestScores.Easy, &p.BestScores.Medium, &p.BestScores.Hard,
			&p.BestTimes.Easy, &p.BestTimes.Medium, &p.BestTimes.Hard, &p.UpdatedAt,
		); err != nil {
			return err
		}
		s.players[p.DeviceID] = p
		if p.Nickname != "" {
			s.nickIndex[NormalizeKey(p.Nickname)] = p.DeviceID
		}
		if p.RecoveryCode != "" {
			s.recoveryIndex[p.RecoveryCode] = p.DeviceID
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	bRows, err := s.db.Query(`SELECT device_id, account_id FROM device_bindings`)
	if err != nil {
		return err
	}
	defer bRows.Close()
	for bRows.Next() {
		var devID, accID string
		if err := bRows.Scan(&devID, &accID); err != nil {
			return err
		}
		s.deviceBindings[devID] = accID
	}
	if err := bRows.Err(); err != nil {
		return err
	}

	for _, sc := range validScopes {
		st := s.scopes[sc]
		list := make([]*Player, 0, len(s.players))
		for _, p := range s.players {
			if isEligible(sc, p) {
				list = append(list, p)
			}
		}
		sort.Slice(list, func(i, j int) bool {
			return comparePlayers(sc, list[i], list[j]) < 0
		})
		st.sorted = list
		for idx, p := range list {
			st.rankMap[p.DeviceID] = idx + 1
		}
		s.rebuildTop30CacheLocked(sc, st)
	}
	return s.loadTankFromSQLite()
}

func (s *Store) resolveAccountIDLocked(deviceID string) string {
	if accID, ok := s.deviceBindings[deviceID]; ok && accID != "" {
		return accID
	}
	return deviceID
}

func (s *Store) allocUniqueRecoveryCodeLocked() (string, error) {
	for i := 0; i < 16; i++ {
		code, err := generateRecoveryCode()
		if err != nil {
			return "", err
		}
		if _, exists := s.recoveryIndex[code]; !exists {
			return code, nil
		}
	}
	return "", errors.New("failed to allocate unique recovery code")
}

func (s *Store) rebuildTop30CacheLocked(scope string, st *scopeState) {
	n := len(st.sorted)
	if n > 30 {
		n = 30
	}
	items := make([]LeaderboardItem, n)
	for i := 0; i < n; i++ {
		p := st.sorted[i]
		items[i] = LeaderboardItem{
			Rank:        i + 1,
			DeviceID:    p.DeviceID,
			Nickname:    p.Nickname,
			DeviceModel: p.DeviceModel,
			Score:       p.scoreFor(scope),
			BestTime:    p.timeFor(scope),
			Wins:        p.Wins,
		}
	}
	st.top30Items = items

	payload, _ := json.Marshal(LeaderboardResponse{
		OK:           true,
		Scope:        scope,
		TotalPlayers: len(st.sorted),
		Items:        items,
		Me:           nil,
	})
	st.top30JSON.Store(&payload)
}

func (s *Store) upsertScopeLocked(scope string, p *Player) {
	st := s.scopes[scope]
	eligible := isEligible(scope, p)
	oldRank := st.rankMap[p.DeviceID]

	if !eligible {
		if oldRank > 0 {
			oldIdx := oldRank - 1
			copy(st.sorted[oldIdx:], st.sorted[oldIdx+1:])
			st.sorted[len(st.sorted)-1] = nil
			st.sorted = st.sorted[:len(st.sorted)-1]
			delete(st.rankMap, p.DeviceID)
			for i := oldIdx; i < len(st.sorted); i++ {
				st.rankMap[st.sorted[i].DeviceID] = i + 1
			}
			if oldIdx < 30 {
				s.rebuildTop30CacheLocked(scope, st)
			}
		}
		return
	}

	oldIdx := -1
	if oldRank > 0 {
		oldIdx = oldRank - 1
		copy(st.sorted[oldIdx:], st.sorted[oldIdx+1:])
		st.sorted[len(st.sorted)-1] = nil
		st.sorted = st.sorted[:len(st.sorted)-1]
	}

	newIdx := sort.Search(len(st.sorted), func(i int) bool {
		return comparePlayers(scope, p, st.sorted[i]) < 0
	})

	st.sorted = append(st.sorted, nil)
	copy(st.sorted[newIdx+1:], st.sorted[newIdx:])
	st.sorted[newIdx] = p

	start := newIdx
	end := len(st.sorted) - 1
	if oldIdx != -1 {
		if oldIdx < start {
			start = oldIdx
		}
		end = oldIdx
		if newIdx > end {
			end = newIdx
		}
	}
	for i := start; i <= end; i++ {
		st.rankMap[st.sorted[i].DeviceID] = i + 1
	}

	if newIdx < 30 || (oldIdx != -1 && oldIdx < 30) {
		s.rebuildTop30CacheLocked(scope, st)
	}
}

func (s *Store) ensurePlayerLocked(accountID, deviceModel string) *Player {
	p, ok := s.players[accountID]
	if !ok {
		model := deviceModel
		if model == "" {
			model = "Xiaomi Band 10"
		}
		code, _ := s.allocUniqueRecoveryCodeLocked()
		p = &Player{
			DeviceID:     accountID,
			RecoveryCode: code,
			DeviceModel:  model,
			UpdatedAt:    time.Now().UnixMilli(),
		}
		s.players[accountID] = p
		if code != "" {
			s.recoveryIndex[code] = accountID
		}
	} else {
		if deviceModel != "" {
			p.DeviceModel = deviceModel
		}
		if p.RecoveryCode == "" {
			if code, err := s.allocUniqueRecoveryCodeLocked(); err == nil {
				p.RecoveryCode = code
				s.recoveryIndex[code] = accountID
			}
		}
	}
	return p
}

func (s *Store) upsertPlayerSQLite(tx *sql.Tx, p Player) error {
	var nickLower sql.NullString
	if p.Nickname != "" {
		nickLower = sql.NullString{String: NormalizeKey(p.Nickname), Valid: true}
	}
	var recCode sql.NullString
	if p.RecoveryCode != "" {
		recCode = sql.NullString{String: p.RecoveryCode, Valid: true}
	}
	_, err := tx.Exec(`
		INSERT INTO players (
			device_id, nickname, nickname_lower, nickname_updated_at, recovery_code, device_model,
			total_score, wins, best_easy, best_medium, best_hard,
			time_easy, time_medium, time_hard, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(device_id) DO UPDATE SET
			nickname = excluded.nickname,
			nickname_lower = excluded.nickname_lower,
			nickname_updated_at = excluded.nickname_updated_at,
			recovery_code = excluded.recovery_code,
			device_model = excluded.device_model,
			total_score = excluded.total_score,
			wins = excluded.wins,
			best_easy = excluded.best_easy,
			best_medium = excluded.best_medium,
			best_hard = excluded.best_hard,
			time_easy = excluded.time_easy,
			time_medium = excluded.time_medium,
			time_hard = excluded.time_hard,
			updated_at = excluded.updated_at
	`,
		p.DeviceID, p.Nickname, nickLower, p.NicknameUpdatedAt, recCode, p.DeviceModel,
		p.TotalScore, p.Wins, p.BestScores.Easy, p.BestScores.Medium, p.BestScores.Hard,
		p.BestTimes.Easy, p.BestTimes.Medium, p.BestTimes.Hard, p.UpdatedAt,
	)
	return err
}

func (s *Store) enqueueDirty(p Player) {
	s.dirtyMu.Lock()
	s.dirtyQueue[p.DeviceID] = p
	shouldSignal := len(s.dirtyQueue) >= 128
	s.dirtyMu.Unlock()
	if shouldSignal {
		select {
		case s.flushCh <- struct{}{}:
		default:
		}
	}
}

func (s *Store) batchFlushLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			_ = s.FlushNow()
		case <-s.flushCh:
			_ = s.FlushNow()
		case <-s.stopCh:
			_ = s.FlushNow()
			return
		}
	}
}

func (s *Store) FlushNow() error {
	s.dirtyMu.Lock()
	if len(s.dirtyQueue) == 0 && len(s.dirtyTankQueue) == 0 {
		s.dirtyMu.Unlock()
		return nil
	}
	batch := s.dirtyQueue
	tankBatch := s.dirtyTankQueue
	s.dirtyQueue = make(map[string]Player, 256)
	s.dirtyTankQueue = make(map[string]TankStats, 256)
	s.dirtyMu.Unlock()

	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	for _, p := range batch {
		if err := s.upsertPlayerSQLite(tx, p); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	for _, ts := range tankBatch {
		if err := s.upsertTankSQLite(tx, ts); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) Close() error {
	close(s.stopCh)
	s.wg.Wait()
	return s.db.Close()
}

func (s *Store) GetPlayer(deviceID string) (*Player, int) {
	id := strings.TrimSpace(deviceID)
	s.mu.RLock()
	defer s.mu.RUnlock()
	accID := s.resolveAccountIDLocked(id)
	p, ok := s.players[accID]
	if !ok {
		return nil, 0
	}
	cp := p.clone()
	return &cp, s.scopes["total"].rankMap[accID]
}

// GetOrRotateRecoveryCode 获取当前账号的 8 位继承码（支持主动重置）
func (s *Store) GetOrRotateRecoveryCode(deviceID string, rotate bool, deviceModel string) (string, *APIError) {
	id := strings.TrimSpace(deviceID)
	if len(id) < 4 || len(id) > 128 {
		return "", &APIError{Status: 400, Code: "INVALID_DEVICE_ID", Message: "无效的设备唯一标识"}
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	accID := s.resolveAccountIDLocked(id)
	p := s.ensurePlayerLocked(accID, deviceModel)
	oldCode := p.RecoveryCode
	needWrite := oldCode == "" || rotate

	if rotate || p.RecoveryCode == "" {
		nextCode, err := s.allocUniqueRecoveryCodeLocked()
		if err != nil {
			return "", &APIError{Status: 500, Code: "CODE_GEN_ERROR", Message: "生成继承码失败"}
		}
		candidate := p.clone()
		candidate.RecoveryCode = nextCode
		candidate.UpdatedAt = time.Now().UnixMilli()

		tx, err := s.db.Begin()
		if err != nil {
			return "", &APIError{Status: 500, Code: "DB_ERROR", Message: "数据库繁忙，请重试"}
		}
		if err := s.upsertPlayerSQLite(tx, candidate); err != nil {
			_ = tx.Rollback()
			return "", &APIError{Status: 500, Code: "DB_ERROR", Message: "保存继承码失败"}
		}
		if err := tx.Commit(); err != nil {
			return "", &APIError{Status: 500, Code: "DB_ERROR", Message: "保存继承码失败"}
		}

		if oldCode != "" && s.recoveryIndex[oldCode] == accID {
			delete(s.recoveryIndex, oldCode)
		}
		p.RecoveryCode = nextCode
		p.UpdatedAt = candidate.UpdatedAt
		s.recoveryIndex[nextCode] = accID
	} else if needWrite {
		s.enqueueDirty(p.clone())
	} else {
		// 确保首次建档的新账号也已同步落库
		tx, err := s.db.Begin()
		if err == nil {
			if s.upsertPlayerSQLite(tx, p.clone()) == nil {
				_ = tx.Commit()
			} else {
				_ = tx.Rollback()
			}
		}
	}

	return p.RecoveryCode, nil
}

// RecoverAccount 新设备输入 8 位继承码认领原账号（防爆破限流 + 成功后自动轮换新码）
func (s *Store) RecoverAccount(deviceID, rawCode, deviceModel string) (Player, int, *APIError) {
	id := strings.TrimSpace(deviceID)
	if len(id) < 4 || len(id) > 128 {
		return Player{}, 0, &APIError{Status: 400, Code: "INVALID_DEVICE_ID", Message: "无效的设备唯一标识"}
	}

	code := NormalizeRecoveryCode(rawCode)
	if len(code) != recoveryCodeLen {
		return Player{}, 0, &APIError{Status: 400, Code: "INVALID_RECOVERY_CODE", Message: "请输入 8 位账号继承码"}
	}

	nowMs := time.Now().UnixMilli()

	s.mu.Lock()
	defer s.mu.Unlock()

	if fs, ok := s.recoveryFails[id]; ok && fs.lockedUntil > nowMs {
		remainMin := int(math.Ceil(float64(fs.lockedUntil-nowMs) / float64(time.Minute.Milliseconds())))
		if remainMin < 1 {
			remainMin = 1
		}
		return Player{}, 0, &APIError{
			Status:  429,
			Code:    "RECOVERY_LOCKED",
			Message: fmt.Sprintf("错误次数过多，请 %d 分钟后再试", remainMin),
		}
	}

	targetAccID, exists := s.recoveryIndex[code]
	if !exists || targetAccID == "" {
		fs := s.recoveryFails[id]
		fs.count++
		if fs.count >= maxRecoveryFailCount {
			fs.count = 0
			fs.lockedUntil = nowMs + recoveryLockDuration.Milliseconds()
		}
		s.recoveryFails[id] = fs
		return Player{}, 0, &APIError{
			Status:  404,
			Code:    "INVALID_RECOVERY_CODE",
			Message: "继承码无效或已失效",
		}
	}

	// 校验通过，清除失败计数
	delete(s.recoveryFails, id)

	currentAccID := s.resolveAccountIDLocked(id)
	targetPlayer := s.players[targetAccID]
	if targetPlayer == nil {
		return Player{}, 0, &APIError{Status: 404, Code: "ACCOUNT_NOT_FOUND", Message: "目标账号不存在"}
	}
	if currentAccID == targetAccID {
		return targetPlayer.clone(), s.scopes["total"].rankMap[targetAccID], nil
	}

	// 继承成功后自动轮换为新的 8 位继承码（防止多人复用同一旧码）
	nextCode, err := s.allocUniqueRecoveryCodeLocked()
	if err != nil {
		return Player{}, 0, &APIError{Status: 500, Code: "CODE_GEN_ERROR", Message: "生成新继承码失败"}
	}

	candidate := targetPlayer.clone()
	candidate.RecoveryCode = nextCode
	if deviceModel != "" {
		candidate.DeviceModel = deviceModel
	}
	candidate.UpdatedAt = nowMs

	tx, err := s.db.Begin()
	if err != nil {
		return Player{}, 0, &APIError{Status: 500, Code: "DB_ERROR", Message: "数据库繁忙，请重试"}
	}
	if _, err := tx.Exec(`
		INSERT INTO device_bindings (device_id, account_id, bound_at)
		VALUES (?, ?, ?)
		ON CONFLICT(device_id) DO UPDATE SET
			account_id = excluded.account_id,
			bound_at = excluded.bound_at
	`, id, targetAccID, nowMs); err != nil {
		_ = tx.Rollback()
		return Player{}, 0, &APIError{Status: 500, Code: "DB_ERROR", Message: "绑定新设备失败"}
	}
	if err := s.upsertPlayerSQLite(tx, candidate); err != nil {
		_ = tx.Rollback()
		return Player{}, 0, &APIError{Status: 500, Code: "DB_ERROR", Message: "更新继承码失败"}
	}
	if err := tx.Commit(); err != nil {
		return Player{}, 0, &APIError{Status: 500, Code: "DB_ERROR", Message: "提交绑定失败"}
	}

	delete(s.recoveryIndex, code)
	s.recoveryIndex[nextCode] = targetAccID
	s.deviceBindings[id] = targetAccID
	targetPlayer.RecoveryCode = nextCode
	targetPlayer.DeviceModel = candidate.DeviceModel
	targetPlayer.UpdatedAt = nowMs

	return targetPlayer.clone(), s.scopes["total"].rankMap[targetAccID], nil
}

// SetNickname 同步写入 SQLite（UNIQUE 强约束 + 每 30 天限改 1 次冷却校验）
func (s *Store) SetNickname(deviceID, rawNickname, deviceModel string) (Player, int, *APIError) {
	id := strings.TrimSpace(deviceID)
	if len(id) < 4 || len(id) > 128 {
		return Player{}, 0, &APIError{Status: 400, Code: "INVALID_DEVICE_ID", Message: "无效的设备唯一标识"}
	}
	nick, vErr := ValidateNickname(rawNickname)
	if vErr != nil {
		return Player{}, 0, vErr
	}
	nextKey := NormalizeKey(nick)

	s.mu.Lock()
	defer s.mu.Unlock()

	accID := s.resolveAccountIDLocked(id)

	if owner, exists := s.nickIndex[nextKey]; exists && owner != accID {
		return Player{}, 0, &APIError{
			Status:  409,
			Code:    "NICKNAME_TAKEN",
			Message: "该昵称已被占用，请更换其他昵称",
		}
	}

	p := s.ensurePlayerLocked(accID, deviceModel)
	hadNickname := p.Nickname != ""
	prevNick := p.Nickname
	prevKey := NormalizeKey(prevNick)

	if hadNickname && prevNick == nick {
		return p.clone(), s.scopes["total"].rankMap[accID], nil
	}

	nowMs := time.Now().UnixMilli()
	cooldownMs := nicknameCooldown.Milliseconds()
	if hadNickname && p.NicknameUpdatedAt > 0 && nowMs-p.NicknameUpdatedAt < cooldownMs {
		remainMs := cooldownMs - (nowMs - p.NicknameUpdatedAt)
		remainDays := int(math.Ceil(float64(remainMs) / float64((24 * time.Hour).Milliseconds())))
		if remainDays < 1 {
			remainDays = 1
		}
		return Player{}, 0, &APIError{
			Status:  429,
			Code:    "NICKNAME_COOLDOWN",
			Message: fmt.Sprintf("昵称每30天仅可修改一次，还需等待%d天", remainDays),
		}
	}

	candidate := p.clone()
	candidate.Nickname = nick
	candidate.NicknameUpdatedAt = nowMs
	candidate.UpdatedAt = nowMs

	tx, err := s.db.Begin()
	if err != nil {
		return Player{}, 0, &APIError{Status: 500, Code: "DB_ERROR", Message: "数据库繁忙，请重试"}
	}
	if err := s.upsertPlayerSQLite(tx, candidate); err != nil {
		_ = tx.Rollback()
		if strings.Contains(err.Error(), "UNIQUE") {
			return Player{}, 0, &APIError{
				Status:  409,
				Code:    "NICKNAME_TAKEN",
				Message: "该昵称已被占用，请更换其他昵称",
			}
		}
		return Player{}, 0, &APIError{Status: 500, Code: "DB_ERROR", Message: "保存昵称失败"}
	}
	if err := tx.Commit(); err != nil {
		return Player{}, 0, &APIError{Status: 500, Code: "DB_ERROR", Message: "保存昵称失败"}
	}

	if prevKey != "" && prevKey != nextKey && s.nickIndex[prevKey] == accID {
		delete(s.nickIndex, prevKey)
	}
	p.Nickname = candidate.Nickname
	p.NicknameUpdatedAt = candidate.NicknameUpdatedAt
	p.UpdatedAt = candidate.UpdatedAt
	s.nickIndex[nextKey] = accID

	for _, sc := range validScopes {
		if !hadNickname {
			s.upsertScopeLocked(sc, p)
		} else {
			r := s.scopes[sc].rankMap[accID]
			if r > 0 && r <= 30 {
				s.rebuildTop30CacheLocked(sc, s.scopes[sc])
			}
		}
	}
	s.refreshTankScopesForAccountLocked(accID, hadNickname)

	return p.clone(), s.scopes["total"].rankMap[accID], nil
}

// SubmitScore 内存增量排序 + 50ms 微批 SQLite WAL 事务持久化
func (s *Store) SubmitScore(deviceID, difficulty string, timeSeconds int, deviceModel string) (int, Player, int, int, *APIError) {
	id := strings.TrimSpace(deviceID)
	if len(id) < 4 || len(id) > 128 {
		return 0, Player{}, 0, 0, &APIError{Status: 400, Code: "INVALID_DEVICE_ID", Message: "无效的设备唯一标识"}
	}
	if difficulty != "easy" && difficulty != "medium" && difficulty != "hard" {
		return 0, Player{}, 0, 0, &APIError{Status: 400, Code: "INVALID_DIFFICULTY", Message: "无效的难度参数"}
	}

	earned := CalculateScore(difficulty, timeSeconds)
	sec := timeSeconds
	if sec < 1 {
		sec = 1
	} else if sec > 3600 {
		sec = 3600
	}

	s.mu.Lock()
	accID := s.resolveAccountIDLocked(id)
	p := s.ensurePlayerLocked(accID, deviceModel)
	p.TotalScore += earned
	p.Wins++

	diffChanged := false
	switch difficulty {
	case "easy":
		if earned > p.BestScores.Easy {
			p.BestScores.Easy = earned
			diffChanged = true
		}
		if p.BestTimes.Easy == 0 || sec < p.BestTimes.Easy {
			p.BestTimes.Easy = sec
			diffChanged = true
		}
	case "medium":
		if earned > p.BestScores.Medium {
			p.BestScores.Medium = earned
			diffChanged = true
		}
		if p.BestTimes.Medium == 0 || sec < p.BestTimes.Medium {
			p.BestTimes.Medium = sec
			diffChanged = true
		}
	case "hard":
		if earned > p.BestScores.Hard {
			p.BestScores.Hard = earned
			diffChanged = true
		}
		if p.BestTimes.Hard == 0 || sec < p.BestTimes.Hard {
			p.BestTimes.Hard = sec
			diffChanged = true
		}
	}
	p.UpdatedAt = time.Now().UnixMilli()

	s.upsertScopeLocked("total", p)
	if diffChanged {
		s.upsertScopeLocked(difficulty, p)
	}

	snap := p.clone()
	totalRank := s.scopes["total"].rankMap[accID]
	diffRank := s.scopes[difficulty].rankMap[accID]
	s.mu.Unlock()

	s.enqueueDirty(snap)
	return earned, snap, totalRank, diffRank, nil
}

// GetLeaderboardJSON 无锁热路径读取 Top30 预序列化 JSON，带 deviceId 时按绑定账号 O(1) 附带本人排名
func (s *Store) GetLeaderboardJSON(scope, deviceID string, limit int) ([]byte, error) {
	validScope := "total"
	if _, ok := s.scopes[scope]; ok {
		validScope = scope
	}
	if limit <= 0 {
		limit = 30
	} else if limit > 100 {
		limit = 100
	}

	st := s.scopes[validScope]
	if deviceID == "" && limit == 30 {
		if ptr := st.top30JSON.Load(); ptr != nil {
			return *ptr, nil
		}
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var items []LeaderboardItem
	if limit == 30 {
		items = st.top30Items
	} else {
		n := len(st.sorted)
		if n > limit {
			n = limit
		}
		items = make([]LeaderboardItem, n)
		for i := 0; i < n; i++ {
			p := st.sorted[i]
			items[i] = LeaderboardItem{
				Rank:        i + 1,
				DeviceID:    p.DeviceID,
				Nickname:    p.Nickname,
				DeviceModel: p.DeviceModel,
				Score:       p.scoreFor(validScope),
				BestTime:    p.timeFor(validScope),
				Wins:        p.Wins,
			}
		}
	}

	var me *MeInfo
	if deviceID != "" {
		accID := s.resolveAccountIDLocked(deviceID)
		if p, ok := s.players[accID]; ok {
			me = &MeInfo{
				Rank:     st.rankMap[accID],
				DeviceID: p.DeviceID,
				Nickname: p.Nickname,
				Score:    p.scoreFor(validScope),
				BestTime: p.timeFor(validScope),
				Wins:     p.Wins,
			}
		}
	}

	return json.Marshal(LeaderboardResponse{
		OK:           true,
		Scope:        validScope,
		TotalPlayers: len(st.sorted),
		Items:        items,
		Me:           me,
	})
}

var ErrNotFound = errors.New("not found")
