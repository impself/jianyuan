package app

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"yuanjian/internal/sandbox"
)

type liveLogObserver struct {
	*ExecutionLogHub
	started chan string
}

func (o liveLogObserver) Start(id string) {
	o.ExecutionLogHub.Start(id)
	o.started <- id
}

func TestExecutionStreamSSEAndRealContainer(t *testing.T) {
	rt := sandbox.DetectRuntime(t.Context(), "")
	if rt.Backend == sandbox.BackendNone {
		t.Skipf("BLOCKED: %s", rt.Reason)
	}
	rig := newChatRig(t)
	hub := NewExecutionLogHub()
	events, err := ListenEventsWithLogs(rig.db, hub)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = events.Close() })

	runner, err := sandbox.NewRunner(rig.db, rig.dataDir, rt.Backend)
	if err != nil {
		t.Fatal(err)
	}
	// 未携带 token 必须被拒。
	badReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, events.URL+"/api/executions/stream?execution_id=e1", nil)
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d, want 401", badResp.StatusCode)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()

	rev, err := rig.db.LatestRevision(t.Context(), rig.project.ProjectID)
	if err != nil {
		t.Fatal(err)
	}
	type doneResult struct {
		res *sandbox.ExecResult
		err error
	}
	execDone := make(chan doneResult, 1)
	observer := liveLogObserver{ExecutionLogHub: hub, started: make(chan string, 1)}
	go func() {
		res, runErr := runner.RunIsolated(ctx, sandbox.ExecSpec{
			ProjectID:    rig.project.ProjectID,
			RevisionID:   rev.RevisionID,
			Kind:         "terminal",
			WorkDir:      rig.project.RootPath,
			ReadOnlyWork: true,
			DeniedPaths:  []string{".env"},
			Image:        "alpine:3.20",
			Command:      []string{"sh", "-c", `printf '\033[32mSTREAM_1\033[0m\n'; sleep 1; printf 'STREAM_2\nTAIL_NO_NL'`},
			Timeout:      15 * time.Second,
			Observer:     observer,
		})
		execDone <- doneResult{res: res, err: runErr}
	}()
	var execID string
	select {
	case execID = <-observer.started:
	case got := <-execDone:
		t.Fatalf("container did not start: %+v (%v)", got.res, got.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, events.URL+"/api/executions/stream?execution_id="+execID+"&after_seq=0", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Yuanjian-Token", events.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status = %d", resp.StatusCode)
	}

	var combined strings.Builder
	var sawFirstAt, finishedAt time.Time
	var sawDone bool
	rd := bufio.NewReader(resp.Body)
	var curEvent string
	for !sawDone {
		line, readErr := rd.ReadString('\n')
		if readErr != nil {
			t.Fatalf("read SSE stream: %v (combined=%q)", readErr, combined.String())
		}
		line = strings.TrimRight(line, "\r\n")
		if ev, ok := strings.CutPrefix(line, "event:"); ok {
			curEvent = strings.TrimSpace(ev)
			continue
		}
		if data, ok := strings.CutPrefix(line, "data:"); ok {
			raw := strings.TrimSpace(data)
			switch curEvent {
			case "log_chunk":
				var chunk ExecutionLogChunk
				if err := json.Unmarshal([]byte(raw), &chunk); err != nil {
					t.Fatalf("decode log_chunk: %v", err)
				}
				combined.Write(chunk.Data)
				if sawFirstAt.IsZero() && strings.Contains(combined.String(), "STREAM_1") {
					sawFirstAt = time.Now()
				}
			case "log_done":
				finishedAt = time.Now()
				sawDone = true
			}
		}
	}

	got := <-execDone
	if got.err != nil || got.res == nil || got.res.Status != "passed" || got.res.ExecutionID != execID {
		t.Fatalf("container run failed: %+v err=%v", got.res, got.err)
	}
	if sawFirstAt.IsZero() || finishedAt.Sub(sawFirstAt) < 400*time.Millisecond {
		t.Fatalf("expected STREAM_1 before container exit (gap=%s, combined=%q)", finishedAt.Sub(sawFirstAt), combined.String())
	}
	if !strings.Contains(combined.String(), "STREAM_2\nTAIL_NO_NL") {
		t.Fatalf("missing streamed output parts: %q", combined.String())
	}
	art, _, err := rig.db.ReadArtifact(ctx, got.res.OutputArtID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(string(art), "STREAM_2\nTAIL_NO_NL") {
		t.Fatalf("artifact tail lost: %q", string(art))
	}
	t.Logf("live SSE verified: gap_before_exit=%s exec=%s", finishedAt.Sub(sawFirstAt), got.res.ExecutionID)
}
