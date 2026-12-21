package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"sync"
)

const (
	maxHubExecBytes = 2 << 20
	maxHubExecs     = 64
)

// ExecutionLogChunk 是容器实时输出的单个 SSE 数据帧。
type ExecutionLogChunk struct {
	ExecutionID string `json:"execution_id"`
	Seq         int64  `json:"seq"`
	Stream      string `json:"stream"`
	Data        []byte `json:"data"`
}

type execLogStream struct {
	chunks   []ExecutionLogChunk
	bytes    int
	nextSeq  int64
	closed   bool
	status   string
	notifyCh chan struct{}
}

// ExecutionLogHub 在内存中按 execution_id 转发容器实时 stdout/stderr 分片，
// 供回环 SSE /api/executions/stream 推送至前端 xterm.js 终端抽屉。
// 单执行带 2 MiB 滑动缓冲上限，避免慢消费或海量输出打爆内存；完整持久化由 Artifact 负责。
type ExecutionLogHub struct {
	mu      sync.Mutex
	order   []string
	streams map[string]*execLogStream
}

func NewExecutionLogHub() *ExecutionLogHub {
	return &ExecutionLogHub{streams: make(map[string]*execLogStream)}
}

func (h *ExecutionLogHub) Start(executionID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ensureLocked(executionID)
}

// Sink 返回可直接传入 sandbox.ExecSpec.OnLogChunk 的回调。
func (h *ExecutionLogHub) Sink(executionID string) func(stream string, chunk []byte) {
	return func(stream string, chunk []byte) {
		h.Publish(executionID, stream, chunk)
	}
}

func (h *ExecutionLogHub) ensureLocked(execID string) *execLogStream {
	if s, ok := h.streams[execID]; ok {
		return s
	}
	for len(h.order) >= maxHubExecs {
		oldest := h.order[0]
		h.order = h.order[1:]
		if st := h.streams[oldest]; st != nil && !st.closed {
			st.closed = true
			close(st.notifyCh)
		}
		delete(h.streams, oldest)
	}
	s := &execLogStream{nextSeq: 1, notifyCh: make(chan struct{})}
	h.streams[execID] = s
	h.order = append(h.order, execID)
	return s
}

func (h *ExecutionLogHub) broadcastLocked(s *execLogStream) {
	close(s.notifyCh)
	s.notifyCh = make(chan struct{})
}

func (h *ExecutionLogHub) Publish(executionID, stream string, chunk []byte) {
	if executionID == "" || len(chunk) == 0 {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.ensureLocked(executionID)
	if s.closed {
		return
	}
	data := append([]byte(nil), chunk...)
	s.chunks = append(s.chunks, ExecutionLogChunk{
		ExecutionID: executionID,
		Seq:         s.nextSeq,
		Stream:      stream,
		Data:        data,
	})
	s.nextSeq++
	s.bytes += len(data)
	for s.bytes > maxHubExecBytes && len(s.chunks) > 1 {
		s.bytes -= len(s.chunks[0].Data)
		s.chunks = s.chunks[1:]
	}
	h.broadcastLocked(s)
}

func (h *ExecutionLogHub) Finish(executionID, status string) {
	if executionID == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.ensureLocked(executionID)
	if s.closed {
		return
	}
	s.closed = true
	s.status = status
	close(s.notifyCh)
}

func (h *ExecutionLogHub) snapshot(executionID string, afterSeq int64) (chunks []ExecutionLogChunk, closed bool, status string, wait <-chan struct{}, exists bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.streams[executionID]
	if !ok {
		return nil, false, "", nil, false
	}
	for _, c := range s.chunks {
		if c.Seq > afterSeq {
			chunks = append(chunks, c)
		}
	}
	if s.closed {
		return chunks, true, s.status, nil, true
	}
	return chunks, false, "", s.notifyCh, true
}

func streamExecutionLogs(hub *ExecutionLogHub, w http.ResponseWriter, r *http.Request) {
	if hub == nil {
		http.Error(w, "execution log stream unavailable", http.StatusServiceUnavailable)
		return
	}
	query := r.URL.Query()
	execID := query.Get("execution_id")
	if execID == "" {
		http.Error(w, "execution_id is required", http.StatusBadRequest)
		return
	}
	var after int64
	if query.Has("after_seq") {
		value, err := strconv.ParseInt(query.Get("after_seq"), 10, 64)
		if err != nil || value < 0 {
			http.Error(w, "invalid after_seq", http.StatusBadRequest)
			return
		}
		after = value
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	controller := http.NewResponseController(w)
	if err := controller.Flush(); err != nil {
		return
	}
	ctx := r.Context()
	for {
		chunks, closed, status, wait, exists := hub.snapshot(execID, after)
		if !exists {
			if _, err := fmt.Fprintf(w, "event: log_done\ndata: {\"execution_id\":%q,\"status\":\"unknown\"}\n\n", execID); err == nil {
				_ = controller.Flush()
			}
			return
		}
		for _, c := range chunks {
			raw, err := json.Marshal(c)
			if err != nil {
				log.Printf("app: encode log chunk %s/%d: %v", execID, c.Seq, err)
				return
			}
			if _, err := fmt.Fprintf(w, "id: %d\nevent: log_chunk\ndata: %s\n\n", c.Seq, raw); err != nil {
				return
			}
			after = c.Seq
		}
		if len(chunks) > 0 && controller.Flush() != nil {
			return
		}
		if closed {
			donePayload, _ := json.Marshal(map[string]string{"execution_id": execID, "status": status})
			_, _ = fmt.Fprintf(w, "event: log_done\ndata: %s\n\n", donePayload)
			_ = controller.Flush()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-wait:
		}
	}
}

// WaitUntilClosed 仅供测试同步确认内存流已收到结束态。
func (h *ExecutionLogHub) WaitUntilClosed(ctx context.Context, executionID string) bool {
	for {
		_, closed, _, wait, exists := h.snapshot(executionID, 0)
		if !exists {
			return false
		}
		if closed {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-wait:
		}
	}
}
