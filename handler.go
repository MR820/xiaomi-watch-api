package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

var (
	healthPayload      = []byte(`{"ok":true,"service":"saolei-leaderboard","engine":"go-sqlite-wal","games":["saolei","tank"]}`)
	notFoundPayload    = []byte(`{"ok":false,"code":"NOT_FOUND","message":"接口不存在"}`)
	invalidJSONPayload = []byte(`{"ok":false,"code":"INVALID_JSON","message":"JSON格式错误"}`)
)

type Server struct {
	store *Store
}

func NewServer(store *Store) *Server {
	return &Server{store: store}
}

func writeRawJSON(w http.ResponseWriter, status int, data []byte) {
	h := w.Header()
	h.Set("Content-Type", "application/json; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		writeRawJSON(w, http.StatusInternalServerError, []byte(`{"ok":false,"code":"ENCODE_ERROR","message":"序列化失败"}`))
		return
	}
	writeRawJSON(w, status, b)
}

func writeAPIError(w http.ResponseWriter, err *APIError) {
	writeJSON(w, err.Status, map[string]any{
		"ok":      false,
		"code":    err.Code,
		"message": err.Message,
	})
}

func (srv *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path

	switch r.Method {
	case http.MethodGet:
		if path == "/api/leaderboard" {
			q := r.URL.Query()
			scope := q.Get("scope")
			deviceID := q.Get("deviceId")
			limit := 30
			if raw := q.Get("limit"); raw != "" {
				if n, err := strconv.Atoi(raw); err == nil {
					limit = n
				}
			}
			b, err := srv.store.GetLeaderboardJSON(scope, deviceID, limit)
			if err != nil {
				writeRawJSON(w, http.StatusInternalServerError, []byte(`{"ok":false,"code":"INTERNAL_ERROR","message":"榜单读取失败"}`))
				return
			}
			writeRawJSON(w, http.StatusOK, b)
			return
		}

		if path == "/api/tank/leaderboard" {
			q := r.URL.Query()
			scope := q.Get("scope")
			deviceID := q.Get("deviceId")
			limit := 30
			if raw := q.Get("limit"); raw != "" {
				if n, err := strconv.Atoi(raw); err == nil {
					limit = n
				}
			}
			b, err := srv.store.GetTankLeaderboardJSON(scope, deviceID, limit)
			if err != nil {
				writeRawJSON(w, http.StatusInternalServerError, []byte(`{"ok":false,"code":"INTERNAL_ERROR","message":"榜单读取失败"}`))
				return
			}
			writeRawJSON(w, http.StatusOK, b)
			return
		}

		if path == "/api/health" {
			writeRawJSON(w, http.StatusOK, healthPayload)
			return
		}

		if strings.HasPrefix(path, "/api/player/") {
			rawID := path[len("/api/player/"):]
			deviceID, err := url.PathUnescape(rawID)
			if err != nil {
				deviceID = rawID
			}
			player, rank := srv.store.GetPlayer(deviceID)
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":     true,
				"player": player,
				"rank":   rank,
			})
			return
		}

		if strings.HasPrefix(path, "/api/tank/player/") {
			rawID := path[len("/api/tank/player/"):]
			deviceID, err := url.PathUnescape(rawID)
			if err != nil {
				deviceID = rawID
			}
			player, tank, bestRank, totalRank := srv.store.GetTankPlayer(deviceID)
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":        true,
				"player":    player,
				"tank":      tank,
				"bestRank":  bestRank,
				"totalRank": totalRank,
			})
			return
		}

		writeRawJSON(w, http.StatusNotFound, notFoundPayload)
		return

	case http.MethodPost:
		body, err := io.ReadAll(io.LimitReader(r.Body, 32*1024))
		if err != nil {
			writeRawJSON(w, http.StatusBadRequest, invalidJSONPayload)
			return
		}

		if path == "/api/score" {
			var req struct {
				DeviceID    string `json:"deviceId"`
				Difficulty  string `json:"difficulty"`
				TimeSeconds int    `json:"timeSeconds"`
				DeviceModel string `json:"deviceModel"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				writeRawJSON(w, http.StatusBadRequest, invalidJSONPayload)
				return
			}
			earned, player, rank, diffRank, apiErr := srv.store.SubmitScore(
				req.DeviceID, req.Difficulty, req.TimeSeconds, req.DeviceModel,
			)
			if apiErr != nil {
				writeAPIError(w, apiErr)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":          true,
				"earnedScore": earned,
				"player":      player,
				"rank":        rank,
				"diffRank":    diffRank,
			})
			return
		}

		if path == "/api/tank/score" {
			var req struct {
				DeviceID    string `json:"deviceId"`
				Nickname    string `json:"nickname"`
				DeviceModel string `json:"deviceModel"`
				Score       int    `json:"score"`
				Wave        int    `json:"wave"`
				Kills       int    `json:"kills"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				writeRawJSON(w, http.StatusBadRequest, invalidJSONPayload)
				return
			}
			isNewBest, player, tank, bestRank, totalRank, apiErr := srv.store.SubmitTankScore(
				req.DeviceID, req.Nickname, req.DeviceModel, req.Score, req.Wave, req.Kills,
			)
			if apiErr != nil {
				writeAPIError(w, apiErr)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":        true,
				"isNewBest": isNewBest,
				"player":    player,
				"tank":      tank,
				"bestRank":  bestRank,
				"totalRank": totalRank,
			})
			return
		}

		if path == "/api/player/nickname" {
			var req struct {
				DeviceID    string `json:"deviceId"`
				Nickname    string `json:"nickname"`
				DeviceModel string `json:"deviceModel"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				writeRawJSON(w, http.StatusBadRequest, invalidJSONPayload)
				return
			}
			player, rank, apiErr := srv.store.SetNickname(req.DeviceID, req.Nickname, req.DeviceModel)
			if apiErr != nil {
				writeAPIError(w, apiErr)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":     true,
				"player": player,
				"rank":   rank,
			})
			return
		}

		if path == "/api/tank/nickname" {
			var req struct {
				DeviceID    string `json:"deviceId"`
				Nickname    string `json:"nickname"`
				DeviceModel string `json:"deviceModel"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				writeRawJSON(w, http.StatusBadRequest, invalidJSONPayload)
				return
			}
			player, _, apiErr := srv.store.SetNickname(req.DeviceID, req.Nickname, req.DeviceModel)
			if apiErr != nil {
				writeAPIError(w, apiErr)
				return
			}
			_, _, bestRank, totalRank := srv.store.GetTankPlayer(req.DeviceID)
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":        true,
				"player":    player,
				"bestRank":  bestRank,
				"totalRank": totalRank,
			})
			return
		}

		if path == "/api/account/recovery-code" {
			var req struct {
				DeviceID    string `json:"deviceId"`
				Rotate      bool   `json:"rotate"`
				DeviceModel string `json:"deviceModel"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				writeRawJSON(w, http.StatusBadRequest, invalidJSONPayload)
				return
			}
			code, apiErr := srv.store.GetOrRotateRecoveryCode(req.DeviceID, req.Rotate, req.DeviceModel)
			if apiErr != nil {
				writeAPIError(w, apiErr)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":           true,
				"recoveryCode": code,
			})
			return
		}

		if path == "/api/account/recover" {
			var req struct {
				DeviceID     string `json:"deviceId"`
				RecoveryCode string `json:"recoveryCode"`
				DeviceModel  string `json:"deviceModel"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				writeRawJSON(w, http.StatusBadRequest, invalidJSONPayload)
				return
			}
			player, rank, apiErr := srv.store.RecoverAccount(req.DeviceID, req.RecoveryCode, req.DeviceModel)
			if apiErr != nil {
				writeAPIError(w, apiErr)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{
				"ok":           true,
				"player":       player,
				"rank":         rank,
				"recoveryCode": player.RecoveryCode,
			})
			return
		}

		writeRawJSON(w, http.StatusNotFound, notFoundPayload)
		return

	default:
		writeRawJSON(w, http.StatusMethodNotAllowed, []byte(`{"ok":false,"code":"METHOD_NOT_ALLOWED","message":"不支持的请求方法"}`))
	}
}
