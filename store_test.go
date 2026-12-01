package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestNicknameUniquenessAndPersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "test.db")
	st, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}

	// 1. 设备 A 绑定昵称
	p1, _, apiErr := st.SetNickname("DEV-BAND10-A", "雷神Pro", "Xiaomi Band 10")
	if apiErr != nil || p1.Nickname != "雷神Pro" {
		t.Fatalf("expected setNickname success, got err=%v", apiErr)
	}

	// 2. 设备 B 尝试大小写不同同名 -> 必须返回 409 NICKNAME_TAKEN
	_, _, dupErr := st.SetNickname("DEV-BAND10P-B", "雷神pro", "Xiaomi Band 10 Pro")
	if dupErr == nil || dupErr.Status != 409 || dupErr.Code != "NICKNAME_TAKEN" {
		t.Fatalf("expected 409 NICKNAME_TAKEN, got %+v", dupErr)
	}

	// 3. 设备 A 在 30 天冷却期内再次改名 -> 必须返回 429 NICKNAME_COOLDOWN
	_, _, coolErr := st.SetNickname("DEV-BAND10-A", "疾风手环", "Xiaomi Band 10")
	if coolErr == nil || coolErr.Status != 429 || coolErr.Code != "NICKNAME_COOLDOWN" {
		t.Fatalf("expected 429 NICKNAME_COOLDOWN, got %+v", coolErr)
	}

	// 模拟已过 31 天冷却期，设备 A 改名成功并释放原昵称给设备 B
	st.mu.Lock()
	st.players["DEV-BAND10-A"].NicknameUpdatedAt -= int64(31 * 24 * 60 * 60 * 1000)
	st.mu.Unlock()
	if _, _, err := st.SetNickname("DEV-BAND10-A", "疾风手环", "Xiaomi Band 10"); err != nil {
		t.Fatalf("rename after cooldown failed: %v", err)
	}
	if _, _, err := st.SetNickname("DEV-BAND10P-B", "雷神Pro", "Xiaomi Band 10 Pro"); err != nil {
		t.Fatalf("expected released nickname to succeed, got %v", err)
	}

	// 4. 提交成绩并验证排序
	e1, _, _, _, err1 := st.SubmitScore("DEV-BAND10-A", "easy", 20, "Xiaomi Band 10")
	e2, _, _, _, err2 := st.SubmitScore("DEV-BAND10P-B", "hard", 50, "Xiaomi Band 10 Pro")
	if err1 != nil || err2 != nil || e2 <= e1 {
		t.Fatalf("submitScore unexpected: e1=%d e2=%d err1=%v err2=%v", e1, e2, err1, err2)
	}

	if err := st.Close(); err != nil {
		t.Fatalf("close failed: %v", err)
	}

	// 5. 重启从 SQLite 恢复并校验数据与 UNIQUE 约束
	st2, err := OpenStore(dbPath)
	if err != nil {
		t.Fatalf("reopen failed: %v", err)
	}
	defer st2.Close()

	_, _, dupAfterRestart := st2.SetNickname("DEV-NEW-C", "疾风手环", "Xiaomi Band 10")
	if dupAfterRestart == nil || dupAfterRestart.Code != "NICKNAME_TAKEN" {
		t.Fatalf("expected NICKNAME_TAKEN after restart, got %+v", dupAfterRestart)
	}

	raw, err := st2.GetLeaderboardJSON("total", "DEV-BAND10-A", 30)
	if err != nil {
		t.Fatalf("GetLeaderboardJSON failed: %v", err)
	}
	var resp LeaderboardResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	if len(resp.Items) != 2 || resp.Items[0].Nickname != "雷神Pro" || resp.Me == nil || resp.Me.Rank != 2 {
		t.Fatalf("unexpected leaderboard: %+v", resp)
	}
}

func TestHTTPEndpoints(t *testing.T) {
	st, err := OpenStore(filepath.Join(t.TempDir(), "http.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv := NewServer(st)

	// Health
	req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "go-sqlite-wal") {
		t.Fatalf("unexpected health: %d %s", rec.Code, rec.Body.String())
	}

	// Nickname
	req = httptest.NewRequest(http.MethodPost, "/api/player/nickname", strings.NewReader(`{"deviceId":"DEV_HTTP_1","nickname":"手环王者","deviceModel":"Xiaomi Band 10 Pro"}`))
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d %s", rec.Code, rec.Body.String())
	}

	// Score
	req = httptest.NewRequest(http.MethodPost, "/api/score", strings.NewReader(`{"deviceId":"DEV_HTTP_1","difficulty":"medium","timeSeconds":45,"deviceModel":"Xiaomi Band 10 Pro"}`))
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d %s", rec.Code, rec.Body.String())
	}

	// Leaderboard
	req = httptest.NewRequest(http.MethodGet, "/api/leaderboard?scope=total&deviceId=DEV_HTTP_1", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "手环王者") {
		t.Fatalf("unexpected leaderboard: %d %s", rec.Code, rec.Body.String())
	}
}

func BenchmarkLeaderboardHotRead5000(b *testing.B) {
	st, err := OpenStore(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()

	for i := 0; i < 5000; i++ {
		id := fmt.Sprintf("DEV_%d", i)
		st.mu.Lock()
		p := st.ensurePlayerLocked(id, "Xiaomi Band 10")
		p.Nickname = fmt.Sprintf("P%d", i)
		p.TotalScore = 100 + (i*37)%2000
		p.Wins = 1 + i%10
		st.nickIndex[NormalizeKey(p.Nickname)] = id
		st.upsertScopeLocked("total", p)
		st.mu.Unlock()
	}

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			data, err := st.GetLeaderboardJSON("total", "", 30)
			if err != nil || len(data) == 0 {
				b.Fatal("empty data")
			}
		}
	})
}

func BenchmarkSubmitScore5000(b *testing.B) {
	st, err := OpenStore(filepath.Join(b.TempDir(), "bench_w.db"))
	if err != nil {
		b.Fatal(err)
	}
	defer st.Close()

	for i := 0; i < 5000; i++ {
		id := fmt.Sprintf("DEV_%d", i)
		st.mu.Lock()
		p := st.ensurePlayerLocked(id, "Xiaomi Band 10")
		p.Nickname = fmt.Sprintf("P%d", i)
		p.TotalScore = 100 + (i*37)%2000
		p.Wins = 1
		st.nickIndex[NormalizeKey(p.Nickname)] = id
		st.upsertScopeLocked("total", p)
		st.mu.Unlock()
	}

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		id := fmt.Sprintf("DEV_%d", i%5000)
		_, _, _, _, apiErr := st.SubmitScore(id, "hard", 40+(i%100), "Xiaomi Band 10")
		if apiErr != nil {
			b.Fatal(apiErr)
		}
	}
}
