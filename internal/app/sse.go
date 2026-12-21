package app

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"yuanjian/internal/store"
)

type EventServer struct {
	URL, Token string
	Logs       *ExecutionLogHub
	server     *http.Server
	done       chan struct{}
	serveErr   error
}

const desktopOrigin = "http://wails.localhost"

func allowedDesktopOrigin(origin string) bool {
	if origin == desktopOrigin {
		return true
	}
	port, ok := strings.CutPrefix(origin, desktopOrigin+":")
	if !ok || port == "" {
		return false
	}
	for i := range len(port) {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	return true
}

func ListenEvents(db *store.DB) (*EventServer, error) {
	return ListenEventsWithLogs(db, NewExecutionLogHub())
}

func ListenEventsWithLogs(db *store.DB, logs *ExecutionLogHub) (*EventServer, error) {
	if logs == nil {
		logs = NewExecutionLogHub()
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	token := rand.Text()
	mux := http.NewServeMux()
	handleOptions := func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if !allowedDesktopOrigin(origin) || r.Header.Get("Access-Control-Request-Method") != "GET" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Access-Control-Allow-Methods", "GET")
		w.Header().Set("Access-Control-Allow-Headers", "X-Yuanjian-Token")
		w.Header().Set("Access-Control-Allow-Private-Network", "true")
		w.WriteHeader(http.StatusNoContent)
	}
	mux.HandleFunc("OPTIONS /api/events", handleOptions)
	mux.HandleFunc("OPTIONS /api/executions/stream", handleOptions)
	mux.HandleFunc("GET /api/events", func(w http.ResponseWriter, r *http.Request) {
		if !authorizeEventRequest(w, r, token) {
			return
		}
		streamTaskEvents(db, w, r)
	})
	mux.HandleFunc("GET /api/executions/stream", func(w http.ResponseWriter, r *http.Request) {
		if !authorizeEventRequest(w, r, token) {
			return
		}
		streamExecutionLogs(logs, w, r)
	})
	s := &EventServer{URL: "http://" + listener.Addr().String(), Token: token, Logs: logs,
		done: make(chan struct{}), server: &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}}
	go func() {
		defer close(s.done)
		if err := s.server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			s.serveErr = err
		}
	}()
	return s, nil
}

func authorizeEventRequest(w http.ResponseWriter, r *http.Request, token string) bool {
	w.Header().Add("Vary", "Origin")
	origin := r.Header.Get("Origin")
	switch {
	case allowedDesktopOrigin(origin):
		w.Header().Set("Access-Control-Allow-Origin", origin)
	case origin == "":
	default:
		http.Error(w, "forbidden", http.StatusForbidden)
		return false
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Yuanjian-Token")), []byte(token)) != 1 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return false
	}
	return true
}

func (s *EventServer) Close() error {
	err := s.server.Close()
	<-s.done
	return errors.Join(err, s.serveErr)
}

type taskEventData struct {
	TaskID  string          `json:"task_id"`
	Seq     int64           `json:"seq"`
	Kind    string          `json:"kind"`
	Payload json.RawMessage `json:"payload"`
}

func streamTaskEvents(db *store.DB, w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	query := r.URL.Query()
	taskID := query.Get("task_id")
	var after int64
	if query.Has("after_seq") {
		value, err := strconv.ParseInt(query.Get("after_seq"), 10, 64)
		if err != nil || value < 0 {
			http.Error(w, "invalid after_seq", http.StatusBadRequest)
			return
		}
		after = value
	}
	if taskID == "" {
		http.Error(w, "task_id is required", http.StatusBadRequest)
		return
	}
	task, err := db.GetTask(ctx, taskID)
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "task not found", http.StatusNotFound)
		return
	}
	if err != nil {
		http.Error(w, "unable to read task", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	controller := http.NewResponseController(w)
	if err := controller.Flush(); err != nil {
		return
	}
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	for {
		events, err := db.ListTaskEvents(ctx, taskID, after)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("app: read events for task %s: %v", taskID, err)
			}
			return
		}
		for _, event := range events {
			data, err := json.Marshal(taskEventData{taskID, event.Seq, event.Kind, event.PayloadJSON})
			if err != nil {
				log.Printf("app: encode event %s/%d: %v", taskID, event.Seq, err)
				return
			}
			if _, err := fmt.Fprintf(w, "id: %d\nevent: task_event\ndata: %s\n\n", event.Seq, data); err != nil {
				return
			}
			after = event.Seq
		}
		if len(events) > 0 && controller.Flush() != nil {
			return
		}
		switch task.State {
		case "completed", "partial", "failed", "cancelled", "waiting_approval", "shelved":
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		task, err = db.GetTask(ctx, taskID)
		if err != nil {
			if ctx.Err() == nil && !errors.Is(err, store.ErrNotFound) {
				log.Printf("app: read stream state for task %s: %v", taskID, err)
			}
			return
		}
	}
}
