package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

var validTankScopes = []string{"best", "total"}

type TankStats struct {
	DeviceID    string `json:"deviceId"`
	BestScore   int    `json:"bestScore"`
	BestWave    int    `json:"bestWave"`
	BestKills   int    `json:"bestKills"`
	TotalScore  int    `json:"totalScore"`
	TotalKills  int    `json:"totalKills"`
	GamesPlayed int    `json:"gamesPlayed"`
	UpdatedAt   int64  `json:"updatedAt"`
}

func (ts *TankStats) clone() TankStats {
	return *ts
}

func (ts *TankStats) scoreFor(scope string) int {
	if scope == "total" {
		return ts.TotalScore
	}
	return ts.BestScore
}

func (ts *TankStats) killsFor(scope string) int {
	if scope == "total" {
		return ts.TotalKills
	}
	return ts.BestKills
}

type TankLeaderboardItem struct {
	Rank        int    `json:"rank"`
	DeviceID    string `json:"deviceId"`
	Nickname    string `json:"nickname"`
	DeviceModel string `json:"deviceModel"`
	Score       int    `json:"score"`
	BestScore   int    `json:"bestScore"`
	TotalScore  int    `json:"totalScore"`
	BestWave    int    `json:"bestWave"`
	Kills       int    `json:"kills"`
	GamesPlayed int    `json:"gamesPlayed"`
}

type TankMeInfo struct {
	Rank        int    `json:"rank"`
	DeviceID    string `json:"deviceId"`
	Nickname    string `json:"nickname"`
	Score       int    `json:"score"`
	BestWave    int    `json:"bestWave"`
	GamesPlayed int    `json:"gamesPlayed"`
}

type TankLeaderboardResponse struct {
	OK           bool                  `json:"ok"`
	Game         string                `json:"game"`
	Scope        string                `json:"scope"`
	TotalPlayers int                   `json:"totalPlayers"`
	Items        []TankLeaderboardItem `json:"items"`
	Me           *TankMeInfo           `json:"me"`
}

type tankScopeState struct {
	sorted     []*TankStats
	rankMap    map[string]int
	top30Items []TankLeaderboardItem
	top30JSON  atomic.Pointer[[]byte]
}

func compareTankStats(scope string, a, b *TankStats) int {
	if scope == "total" {
		if b.TotalScore != a.TotalScore {
			if b.TotalScore > a.TotalScore {
				return 1
			}
			return -1
		}
		if b.BestScore != a.BestScore {
			if b.BestScore > a.BestScore {
				return 1
			}
			return -1
		}
		if b.TotalKills != a.TotalKills {
			if b.TotalKills > a.TotalKills {
				return 1
			}
			return -1
		}
		return strings.Compare(a.DeviceID, b.DeviceID)
	}
	if b.BestScore != a.BestScore {
		if b.BestScore > a.BestScore {
			return 1
		}
		return -1
	}
	if b.BestWave != a.BestWave {
		if b.BestWave > a.BestWave {
			return 1
		}
		return -1
	}
	if b.BestKills != a.BestKills {
		if b.BestKills > a.BestKills {
			return 1
		}
		return -1
	}
	return strings.Compare(a.DeviceID, b.DeviceID)
}

func (s *Store) isTankEligibleLocked(scope string, ts *TankStats) bool {
	if ts == nil {
		return false
	}
	p := s.players[ts.DeviceID]
	if p == nil || p.Nickname == "" {
		return false
	}
	return ts.scoreFor(scope) > 0
}

func (s *Store) initTankSchema() error {
	_, err := s.db.Exec(`
	CREATE TABLE IF NOT EXISTS tank_stats (
		device_id    TEXT PRIMARY KEY,
		best_score   INTEGER NOT NULL DEFAULT 0,
		best_wave    INTEGER NOT NULL DEFAULT 0,
		best_kills   INTEGER NOT NULL DEFAULT 0,
		total_score  INTEGER NOT NULL DEFAULT 0,
		total_kills  INTEGER NOT NULL DEFAULT 0,
		games_played INTEGER NOT NULL DEFAULT 0,
		updated_at   INTEGER NOT NULL
	);`)
	return err
}

func (s *Store) loadTankFromSQLite() error {
	rows, err := s.db.Query(`
		SELECT device_id, best_score, best_wave, best_kills,
		       total_score, total_kills, games_played, updated_at
		FROM tank_stats
	`)
	if err != nil {
		return err
	}
	defer rows.Close()

	for rows.Next() {
		ts := &TankStats{}
		if err := rows.Scan(
			&ts.DeviceID, &ts.BestScore, &ts.BestWave, &ts.BestKills,
			&ts.TotalScore, &ts.TotalKills, &ts.GamesPlayed, &ts.UpdatedAt,
		); err != nil {
			return err
		}
		s.tankStats[ts.DeviceID] = ts
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, sc := range validTankScopes {
		st := s.tankScopes[sc]
		list := make([]*TankStats, 0, len(s.tankStats))
		for _, ts := range s.tankStats {
			if s.isTankEligibleLocked(sc, ts) {
				list = append(list, ts)
			}
		}
		sort.Slice(list, func(i, j int) bool {
			return compareTankStats(sc, list[i], list[j]) < 0
		})
		st.sorted = list
		for idx, ts := range list {
			st.rankMap[ts.DeviceID] = idx + 1
		}
		s.rebuildTankTop30CacheLocked(sc, st)
	}
	return nil
}

func (s *Store) upsertTankSQLite(tx *sql.Tx, ts TankStats) error {
	_, err := tx.Exec(`
		INSERT INTO tank_stats (
			device_id, best_score, best_wave, best_kills,
			total_score, total_kills, games_played, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(device_id) DO UPDATE SET
			best_score = excluded.best_score,
			best_wave = excluded.best_wave,
			best_kills = excluded.best_kills,
			total_score = excluded.total_score,
			total_kills = excluded.total_kills,
			games_played = excluded.games_played,
			updated_at = excluded.updated_at
	`,
		ts.DeviceID, ts.BestScore, ts.BestWave, ts.BestKills,
		ts.TotalScore, ts.TotalKills, ts.GamesPlayed, ts.UpdatedAt,
	)
	return err
}

func (s *Store) enqueueDirtyTank(ts TankStats) {
	s.dirtyMu.Lock()
	s.dirtyTankQueue[ts.DeviceID] = ts
	shouldSignal := len(s.dirtyQueue)+len(s.dirtyTankQueue) >= 128
	s.dirtyMu.Unlock()
	if shouldSignal {
		select {
		case s.flushCh <- struct{}{}:
		default:
		}
	}
}

func (s *Store) rebuildTankTop30CacheLocked(scope string, st *tankScopeState) {
	n := len(st.sorted)
	if n > 30 {
		n = 30
	}
	items := make([]TankLeaderboardItem, n)
	for i := 0; i < n; i++ {
		ts := st.sorted[i]
		p := s.players[ts.DeviceID]
		nick := ""
		model := ""
		if p != nil {
			nick = p.Nickname
			model = p.DeviceModel
		}
		items[i] = TankLeaderboardItem{
			Rank:        i + 1,
			DeviceID:    ts.DeviceID,
			Nickname:    nick,
			DeviceModel: model,
			Score:       ts.scoreFor(scope),
			BestScore:   ts.BestScore,
			TotalScore:  ts.TotalScore,
			BestWave:    ts.BestWave,
			Kills:       ts.killsFor(scope),
			GamesPlayed: ts.GamesPlayed,
		}
	}
	st.top30Items = items

	payload, _ := json.Marshal(TankLeaderboardResponse{
		OK:           true,
		Game:         "tank",
		Scope:        scope,
		TotalPlayers: len(st.sorted),
		Items:        items,
		Me:           nil,
	})
	st.top30JSON.Store(&payload)
}

func (s *Store) upsertTankScopeLocked(scope string, ts *TankStats) {
	st := s.tankScopes[scope]
	eligible := s.isTankEligibleLocked(scope, ts)
	oldRank := st.rankMap[ts.DeviceID]

	if !eligible {
		if oldRank > 0 {
			oldIdx := oldRank - 1
			copy(st.sorted[oldIdx:], st.sorted[oldIdx+1:])
			st.sorted[len(st.sorted)-1] = nil
			st.sorted = st.sorted[:len(st.sorted)-1]
			delete(st.rankMap, ts.DeviceID)
			for i := oldIdx; i < len(st.sorted); i++ {
				st.rankMap[st.sorted[i].DeviceID] = i + 1
			}
			if oldIdx < 30 {
				s.rebuildTankTop30CacheLocked(scope, st)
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
		return compareTankStats(scope, ts, st.sorted[i]) < 0
	})

	st.sorted = append(st.sorted, nil)
	copy(st.sorted[newIdx+1:], st.sorted[newIdx:])
	st.sorted[newIdx] = ts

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
		s.rebuildTankTop30CacheLocked(scope, st)
	}
}

func (s *Store) ensureTankStatsLocked(accountID string) *TankStats {
	ts, ok := s.tankStats[accountID]
	if !ok {
		ts = &TankStats{
			DeviceID:  accountID,
			UpdatedAt: time.Now().UnixMilli(),
		}
		s.tankStats[accountID] = ts
	}
	return ts
}

func (s *Store) assignDefaultTankNicknameLocked(p *Player, preferredRaw string) bool {
	if p.Nickname != "" {
		return false
	}
	if preferredRaw != "" {
		if nick, vErr := ValidateNickname(preferredRaw); vErr == nil {
			key := NormalizeKey(nick)
			if owner, exists := s.nickIndex[key]; !exists || owner == p.DeviceID {
				p.Nickname = nick
				p.NicknameUpdatedAt = time.Now().UnixMilli()
				s.nickIndex[key] = p.DeviceID
				return true
			}
		}
	}
	// 自动分配唯一默认呼号，避免未手动设昵称的玩家无法上榜
	clean := make([]byte, 0, len(p.DeviceID))
	for i := 0; i < len(p.DeviceID); i++ {
		c := p.DeviceID[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			clean = append(clean, c)
		}
	}
	suffix := "0001"
	if len(clean) >= 4 {
		suffix = strings.ToUpper(string(clean[len(clean)-4:]))
	} else if len(clean) > 0 {
		suffix = strings.ToUpper(string(clean))
	}
	candidate := "战车_" + suffix
	seq := 1
	for {
		key := NormalizeKey(candidate)
		if owner, exists := s.nickIndex[key]; !exists || owner == p.DeviceID {
			p.Nickname = candidate
			p.NicknameUpdatedAt = time.Now().UnixMilli()
			s.nickIndex[key] = p.DeviceID
			return true
		}
		candidate = fmt.Sprintf("战车_%s%d", suffix[:min(2, len(suffix))], seq)
		seq++
	}
}

func (s *Store) refreshTankScopesForAccountLocked(accountID string, hadNickname bool) {
	ts, ok := s.tankStats[accountID]
	if !ok {
		return
	}
	for _, sc := range validTankScopes {
		if !hadNickname {
			s.upsertTankScopeLocked(sc, ts)
		} else {
			r := s.tankScopes[sc].rankMap[accountID]
			if r > 0 && r <= 30 {
				s.rebuildTankTop30CacheLocked(sc, s.tankScopes[sc])
			}
		}
	}
}

func (s *Store) GetTankPlayer(deviceID string) (*Player, *TankStats, int, int) {
	id := strings.TrimSpace(deviceID)
	s.mu.RLock()
	defer s.mu.RUnlock()
	accID := s.resolveAccountIDLocked(id)
	p := s.players[accID]
	ts := s.tankStats[accID]
	var pCopy *Player
	if p != nil {
		cp := p.clone()
		pCopy = &cp
	}
	var tsCopy *TankStats
	if ts != nil {
		ct := ts.clone()
		tsCopy = &ct
	}
	return pCopy, tsCopy, s.tankScopes["best"].rankMap[accID], s.tankScopes["total"].rankMap[accID]
}

// SubmitTankScore 提交坦克大战积分（内存增量排序 + 50ms 微批 SQLite WAL 落盘 + 基础防刷校验）
func (s *Store) SubmitTankScore(deviceID, nickname, deviceModel string, score, wave, kills int) (bool, Player, TankStats, int, int, *APIError) {
	id := strings.TrimSpace(deviceID)
	if len(id) < 4 || len(id) > 128 {
		return false, Player{}, TankStats{}, 0, 0, &APIError{Status: 400, Code: "INVALID_DEVICE_ID", Message: "无效的设备唯一标识"}
	}
	if score <= 0 || score > 500000 {
		return false, Player{}, TankStats{}, 0, 0, &APIError{Status: 400, Code: "INVALID_SCORE", Message: "无效的积分数值"}
	}
	if wave < 1 {
		wave = 1
	} else if wave > 200 {
		wave = 200
	}
	if kills < 0 {
		kills = 0
	} else if kills > 5000 {
		kills = 5000
	}
	maxPlausible := wave*8000 + kills*1200 + 5000
	if score > maxPlausible {
		return false, Player{}, TankStats{}, 0, 0, &APIError{Status: 400, Code: "IMPLAUSIBLE_SCORE", Message: "积分与波次击杀不匹配"}
	}

	nowMs := time.Now().UnixMilli()

	s.mu.Lock()
	accID := s.resolveAccountIDLocked(id)
	p := s.ensurePlayerLocked(accID, deviceModel)
	s.assignDefaultTankNicknameLocked(p, nickname)
	p.UpdatedAt = nowMs

	ts := s.ensureTankStatsLocked(accID)
	isNewBest := false
	if score > ts.BestScore {
		ts.BestScore = score
		ts.BestWave = wave
		ts.BestKills = kills
		isNewBest = true
	} else if wave > ts.BestWave {
		ts.BestWave = wave
	}
	ts.TotalScore += score
	ts.TotalKills += kills
	ts.GamesPlayed++
	ts.UpdatedAt = nowMs

	s.upsertTankScopeLocked("best", ts)
	s.upsertTankScopeLocked("total", ts)

	pSnap := p.clone()
	tSnap := ts.clone()
	bestRank := s.tankScopes["best"].rankMap[accID]
	totalRank := s.tankScopes["total"].rankMap[accID]
	s.mu.Unlock()

	s.enqueueDirty(pSnap)
	s.enqueueDirtyTank(tSnap)
	return isNewBest, pSnap, tSnap, bestRank, totalRank, nil
}

// GetTankLeaderboardJSON 无锁热路径读取坦克大战 Top30 预序列化 JSON
func (s *Store) GetTankLeaderboardJSON(scope, deviceID string, limit int) ([]byte, error) {
	validScope := "best"
	if scope == "total" {
		validScope = "total"
	}
	if limit <= 0 {
		limit = 30
	} else if limit > 100 {
		limit = 100
	}

	st := s.tankScopes[validScope]
	if deviceID == "" && limit == 30 {
		if ptr := st.top30JSON.Load(); ptr != nil {
			return *ptr, nil
		}
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var items []TankLeaderboardItem
	if limit == 30 {
		items = st.top30Items
	} else {
		n := len(st.sorted)
		if n > limit {
			n = limit
		}
		items = make([]TankLeaderboardItem, n)
		for i := 0; i < n; i++ {
			ts := st.sorted[i]
			p := s.players[ts.DeviceID]
			nick := ""
			model := ""
			if p != nil {
				nick = p.Nickname
				model = p.DeviceModel
			}
			items[i] = TankLeaderboardItem{
				Rank:        i + 1,
				DeviceID:    ts.DeviceID,
				Nickname:    nick,
				DeviceModel: model,
				Score:       ts.scoreFor(validScope),
				BestScore:   ts.BestScore,
				TotalScore:  ts.TotalScore,
				BestWave:    ts.BestWave,
				Kills:       ts.killsFor(validScope),
				GamesPlayed: ts.GamesPlayed,
			}
		}
	}

	var me *TankMeInfo
	if deviceID != "" {
		accID := s.resolveAccountIDLocked(deviceID)
		if ts, ok := s.tankStats[accID]; ok {
			nick := ""
			if p := s.players[accID]; p != nil {
				nick = p.Nickname
			}
			me = &TankMeInfo{
				Rank:        st.rankMap[accID],
				DeviceID:    ts.DeviceID,
				Nickname:    nick,
				Score:       ts.scoreFor(validScope),
				BestWave:    ts.BestWave,
				GamesPlayed: ts.GamesPlayed,
			}
		}
	}

	return json.Marshal(TankLeaderboardResponse{
		OK:           true,
		Game:         "tank",
		Scope:        validScope,
		TotalPlayers: len(st.sorted),
		Items:        items,
		Me:           me,
	})
}
