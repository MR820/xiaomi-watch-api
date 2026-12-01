package main

import (
	"path/filepath"
	"testing"
)

func TestAccountRecoveryAcrossDevices(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "recover.db")
	st, err := OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}

	// 旧设备（手环10）建立昵称并赢一局
	pOld, _, apiErr := st.SetNickname("OLD-BAND10", "跨设备王者", "Xiaomi Band 10")
	if apiErr != nil || len(pOld.RecoveryCode) != 8 {
		t.Fatalf("expected 8-char recoveryCode, got %+v err=%v", pOld, apiErr)
	}
	_, _, _, _, errScore := st.SubmitScore("OLD-BAND10", "hard", 40, "Xiaomi Band 10")
	if errScore != nil {
		t.Fatal(errScore)
	}
	oldCode := pOld.RecoveryCode

	// 测试防爆破：新设备连续输错 5 次后第 6 次必须返回 429 RECOVERY_LOCKED
	for i := 0; i < 5; i++ {
		_, _, e := st.RecoverAccount("BRUTE-DEV", "AAAA2222", "Xiaomi Band 10 Pro")
		if e == nil || e.Code != "INVALID_RECOVERY_CODE" {
			t.Fatalf("attempt %d expected INVALID_RECOVERY_CODE, got %+v", i, e)
		}
	}
	_, _, lockedErr := st.RecoverAccount("BRUTE-DEV", oldCode, "Xiaomi Band 10 Pro")
	if lockedErr == nil || lockedErr.Status != 429 || lockedErr.Code != "RECOVERY_LOCKED" {
		t.Fatalf("expected 429 RECOVERY_LOCKED, got %+v", lockedErr)
	}

	// 正常新设备（手环10 Pro）输入带连字符的 8 位继承码 -> 继承原账号全部积分和昵称
	formatted := oldCode[:4] + "-" + oldCode[4:]
	recovered, rank, recErr := st.RecoverAccount("NEW-BAND10PRO", formatted, "Xiaomi Band 10 Pro")
	if recErr != nil {
		t.Fatalf("recover failed: %+v", recErr)
	}
	if recovered.Nickname != "跨设备王者" || recovered.TotalScore == 0 || rank != 1 {
		t.Fatalf("unexpected recovered player: %+v rank=%d", recovered, rank)
	}
	if recovered.RecoveryCode == oldCode {
		t.Fatalf("expected recovery code to rotate after use")
	}

	// 旧码再次使用必须失效
	_, _, reuseErr := st.RecoverAccount("THIRD-DEV", oldCode, "Xiaomi Band 10")
	if reuseErr == nil || reuseErr.Code != "INVALID_RECOVERY_CODE" {
		t.Fatalf("expected old code invalidated, got %+v", reuseErr)
	}

	// 新设备继续上报成绩，累加到原账号
	_, afterP, _, _, subErr := st.SubmitScore("NEW-BAND10PRO", "easy", 15, "Xiaomi Band 10 Pro")
	if subErr != nil || afterP.Wins != 2 {
		t.Fatalf("expected wins=2 on recovered account, got %+v err=%v", afterP, subErr)
	}

	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	// 重启后新设备依然映射到原账号
	st2, err := OpenStore(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()

	reloaded, r2 := st2.GetPlayer("NEW-BAND10PRO")
	if reloaded == nil || reloaded.Nickname != "跨设备王者" || reloaded.Wins != 2 || r2 != 1 {
		t.Fatalf("expected binding persisted after restart, got %+v rank=%d", reloaded, r2)
	}
}
