package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestTankLeaderboardAndPersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "tank.db")
	st, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}

	// 1. 扫雷玩家提交，确认与坦克大战数据完全隔离
	if _, _, err := st.SetNickname("DEV_SL_1", "扫雷大师", "Xiaomi Band 10"); err != nil {
		t.Fatalf("saolei SetNickname failed: %v", err)
	}
	if _, _, _, _, err := st.SubmitScore("DEV_SL_1", "easy", 20, "Xiaomi Band 10"); err != nil {
		t.Fatalf("saolei SubmitScore failed: %v", err)
	}

	// 2. 坦克大战玩家提交（自动绑定昵称 + 单局榜/总分榜）
	isBest1, p1, ts1, bRank1, tRank1, apiErr := st.SubmitTankScore("TK_DEV_1", "雷霆战车88", "Xiaomi Watch S5", 4550, 4, 28)
	if apiErr != nil || !isBest1 || p1.Nickname != "雷霆战车88" || ts1.BestScore != 4550 || bRank1 != 1 || tRank1 != 1 {
		t.Fatalf("unexpected tank submit 1: isBest=%v p=%+v ts=%+v b=%d t=%d err=%v", isBest1, p1, ts1, bRank1, tRank1, apiErr)
	}

	// 玩家 2 打两局：2200 + 3000 = 5200（总分反超玩家 1，单局仍排第 2）
	if _, _, _, _, _, err := st.SubmitTankScore("TK_DEV_2", "铁甲先锋66", "Xiaomi Band 10 Pro", 2200, 2, 14); err != nil {
		t.Fatalf("tank submit 2a failed: %v", err)
	}
	isBest2, _, ts2, bRank2, tRank2, err2 := st.SubmitTankScore("TK_DEV_2", "铁甲先锋66", "Xiaomi Band 10 Pro", 3000, 3, 19)
	if err2 != nil || !isBest2 || ts2.TotalScore != 5200 || bRank2 != 2 || tRank2 != 1 {
		t.Fatalf("unexpected tank submit 2b: isBest=%v ts=%+v b=%d t=%d err=%v", isBest2, ts2, bRank2, tRank2, err2)
	}

	// 3. 防刷分拦截
	if _, _, _, _, _, cheatErr := st.SubmitTankScore("TK_CHEAT", "刷分测试", "Watch", 99999, 1, 1); cheatErr == nil || cheatErr.Code != "IMPLAUSIBLE_SCORE" {
		t.Fatalf("expected IMPLAUSIBLE_SCORE, got %+v", cheatErr)
	}

	// 4. 扫雷榜单不受坦克大战数据污染
	slRaw, err := st.GetLeaderboardJSON("total", "", 30)
	if err != nil {
		t.Fatal(err)
	}
	var slResp LeaderboardResponse
	_ = json.Unmarshal(slRaw, &slResp)
	if slResp.TotalPlayers != 1 {
		t.Fatalf("saolei leaderboard contaminated: totalPlayers=%d", slResp.TotalPlayers)
	}

	// 5. 关闭并从 SQLite 重启恢复，验证坦克大战双榜与账号继承码互通
	recCode, recErr := st.GetOrRotateRecoveryCode("TK_DEV_2", false, "Xiaomi Band 10 Pro")
	if recErr != nil || len(recCode) != 8 {
		t.Fatalf("recovery code failed: code=%q err=%v", recCode, recErr)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	st2, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer st2.Close()

	// 新设备通过 8 位继承码找回 TK_DEV_2 账号，应直接看到原有坦克排名
	if _, _, err := st2.RecoverAccount("TK_NEW_WATCH", recCode, "Xiaomi Watch S5"); err != nil {
		t.Fatalf("RecoverAccount failed: %v", err)
	}

	bestRaw, err := st2.GetTankLeaderboardJSON("best", "TK_NEW_WATCH", 10)
	if err != nil {
		t.Fatal(err)
	}
	var bestResp TankLeaderboardResponse
	if err := json.Unmarshal(bestRaw, &bestResp); err != nil {
		t.Fatal(err)
	}
	if bestResp.TotalPlayers != 2 || bestResp.Items[0].Nickname != "雷霆战车88" || bestResp.Me == nil || bestResp.Me.Rank != 2 {
		t.Fatalf("unexpected best board after restart: %+v", bestResp)
	}

	totalRaw, err := st2.GetTankLeaderboardJSON("total", "TK_NEW_WATCH", 10)
	if err != nil {
		t.Fatal(err)
	}
	var totalResp TankLeaderboardResponse
	if err := json.Unmarshal(totalRaw, &totalResp); err != nil {
		t.Fatal(err)
	}
	if totalResp.Items[0].Nickname != "铁甲先锋66" || totalResp.Items[0].Score != 5200 || totalResp.Me == nil || totalResp.Me.Rank != 1 {
		t.Fatalf("unexpected total board after restart: %+v", totalResp)
	}
}

func TestTankHTTPEndpoints(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), "tank_http.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv := NewServer(st)

	// Health includes tank
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"tank"`) {
		t.Fatalf("unexpected health: %d %s", rec.Code, rec.Body.String())
	}

	// Submit tank score
	req = httptest.NewRequest(http.MethodPost, "/api/tank/score", strings.NewReader(`{"deviceId":"TK_HTTP_1","nickname":"烈焰炮手12","deviceModel":"Xiaomi Watch S5","score":3600,"wave":3,"kills":22}`))
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"bestRank":1`) {
		t.Fatalf("unexpected tank score resp: %d %s", rec.Code, rec.Body.String())
	}

	// Get tank leaderboard
	req = httptest.NewRequest(http.MethodGet, "/api/tank/leaderboard?scope=best&deviceId=TK_HTTP_1&limit=8", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "烈焰炮手12") {
		t.Fatalf("unexpected tank leaderboard: %d %s", rec.Code, rec.Body.String())
	}

	// Get tank player
	req = httptest.NewRequest(http.MethodGet, "/api/tank/player/TK_HTTP_1", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"bestScore":3600`) {
		t.Fatalf("unexpected tank player: %d %s", rec.Code, rec.Body.String())
	}

	// Nickname cooldown / dedup via /api/tank/nickname
	req = httptest.NewRequest(http.MethodPost, "/api/tank/nickname", strings.NewReader(`{"deviceId":"TK_HTTP_2","nickname":"烈焰炮手12","deviceModel":"Xiaomi Band 10"}`))
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 409 {
		t.Fatalf("expected 409 for duplicate tank nickname, got %d %s", rec.Code, rec.Body.String())
	}
}
