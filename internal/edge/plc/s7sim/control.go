package s7sim

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
)

// ControlHandler 返回仅绑定回环地址使用的控制面。
//
// 用途：没有现成业务脉冲点表的工位，由测试脚本通过这里注入信号
// （写 SlotChange、Start 等），而不是在模拟器里伪造业务事件。
// 模拟器只负责 PLC 内存。
func (s *Sim) ControlHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/write", s.handleControlWrite)
	mux.HandleFunc("/snapshot", s.handleControlSnapshot)
	mux.HandleFunc("/tick", s.handleControlTick)
	mux.HandleFunc("/areas", s.handleControlAreas)
	return mux
}

type controlWriteReq struct {
	DB     int    `json:"db"`
	Offset int    `json:"offset"`
	Data   []byte `json:"data"` // JSON 里是 base64
	Hex    string `json:"hex"`  // 可选：手写十六进制，方便 curl
}

func (s *Sim) handleControlWrite(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	var req controlWriteReq
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid json: " + err.Error()})
		return
	}
	data := req.Data
	if req.Hex != "" {
		decoded, err := hex.DecodeString(req.Hex)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid hex: " + err.Error()})
			return
		}
		data = decoded
	}
	if len(data) == 0 {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "data or hex required"})
		return
	}
	if err := s.Write(req.DB, req.Offset, data); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "db": req.DB, "offset": req.Offset, "length": len(data)})
}

func (s *Sim) handleControlSnapshot(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "GET required"})
		return
	}
	q := r.URL.Query()
	rawDB := q.Get("db")
	if rawDB == "" {
		writeJSON(w, http.StatusOK, map[string]any{"areas": s.Areas()})
		return
	}
	db, err := strconv.Atoi(rawDB)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "db must be an integer"})
		return
	}

	offset := 0
	if v := q.Get("offset"); v != "" {
		offset, err = strconv.Atoi(v)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "offset must be an integer"})
			return
		}
	}
	size := -1
	if v := q.Get("size"); v != "" {
		size, err = strconv.Atoi(v)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "size must be an integer"})
			return
		}
	} else {
		// 未指定 size 时读整个区；先确认 DB 存在，避免用错长度。
		areas := s.Areas()
		found := false
		for _, a := range areas {
			if a.DB == db {
				size = a.Size - offset
				found = true
				break
			}
		}
		if !found {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "db not configured"})
			return
		}
	}

	buf, err := s.Snapshot(db, offset, size)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"db":     db,
		"offset": offset,
		"size":   size,
		"hex":    hex.EncodeToString(buf),
	})
}

func (s *Sim) handleControlTick(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "POST required"})
		return
	}
	s.Tick()
	s.mu.Lock()
	ticks := s.ticks
	s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "ticks": ticks})
}

func (s *Sim) handleControlAreas(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "GET required"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"areas": s.Areas()})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
