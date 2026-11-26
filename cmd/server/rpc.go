package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"node-agent/internal/transport"
)

var (
	rpcWaitersMu sync.Mutex
	rpcWaiters   = map[string]chan transport.ControlRPCResponse{}

	rpcQueuesMu sync.Mutex
	rpcQueues   = map[string]chan transport.ControlRPCRequest{}
)

func getRPCQueue(nodeID string) chan transport.ControlRPCRequest {
	rpcQueuesMu.Lock()
	defer rpcQueuesMu.Unlock()
	if ch, ok := rpcQueues[nodeID]; ok {
		return ch
	}
	ch := make(chan transport.ControlRPCRequest, 32)
	rpcQueues[nodeID] = ch
	return ch
}

func newRPCID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "rpc_" + hex.EncodeToString(b)
}

func registerRPCWaiter(rpcID string) chan transport.ControlRPCResponse {
	ch := make(chan transport.ControlRPCResponse, 1)
	rpcWaitersMu.Lock()
	rpcWaiters[rpcID] = ch
	rpcWaitersMu.Unlock()
	return ch
}

func unregisterRPCWaiter(rpcID string) {
	rpcWaitersMu.Lock()
	delete(rpcWaiters, rpcID)
	rpcWaitersMu.Unlock()
}

func resolveRPCWaiter(resp transport.ControlRPCResponse) bool {
	if resp.RPCID == "" {
		return false
	}
	rpcWaitersMu.Lock()
	ch := rpcWaiters[resp.RPCID]
	if ch != nil {
		delete(rpcWaiters, resp.RPCID)
	}
	rpcWaitersMu.Unlock()
	if ch == nil {
		return false
	}
	select {
	case ch <- resp:
	default:
	}
	return true
}

func dispatchControlRPCGRPC(nodeID string, req transport.ControlRPCRequest) bool {
	grpcSessions.RLock()
	s := grpcSessions.m[nodeID]
	grpcSessions.RUnlock()
	if s == nil {
		return false
	}
	select {
	case s.out <- &transport.ServerFrame{ControlRPC: &req}:
		return true
	default:
		return false
	}
}

func registerRPCRoutes(r chi.Router) {
	// Fast non-blocking Control RPC endpoint (exec, stage_files, probe_bins).
	r.Post("/api/rpc", func(w http.ResponseWriter, r *http.Request) {
		var req transport.ControlRPCRequest
		if err := transport.ReadJSON(r, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if strings.TrimSpace(req.RPCID) == "" {
			req.RPCID = newRPCID()
		}
		nodeID := strings.TrimSpace(r.URL.Query().Get("node_id"))
		if nodeID == "" {
			picked, status, err := pickDispatchNode(reg.List(), req.Workspace, "")
			if err != nil {
				http.Error(w, err.Error(), status)
				return
			}
			nodeID = picked
		}
		waitCh := registerRPCWaiter(req.RPCID)
		defer unregisterRPCWaiter(req.RPCID)

		if !dispatchControlRPCGRPC(nodeID, req) {
			q := getRPCQueue(nodeID)
			select {
			case q <- req:
			default:
				http.Error(w, "node rpc queue full", http.StatusServiceUnavailable)
				return
			}
		}

		timeout := time.Duration(req.TimeoutMs)*time.Millisecond + 3*time.Second
		if timeout < 18*time.Second {
			timeout = 18 * time.Second
		}
		if timeout > 65*time.Second {
			timeout = 65 * time.Second
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		select {
		case resp := <-waitCh:
			transport.WriteJSON(w, http.StatusOK, resp)
		case <-ctx.Done():
			http.Error(w, "control rpc timeout", http.StatusGatewayTimeout)
		}
	})

	// HTTP fallback poll/reply for Control RPC when worker is on HTTP lane.
	r.Get("/api/nodes/{id}/rpc/poll", func(w http.ResponseWriter, r *http.Request) {
		id := chi.URLParam(r, "id")
		if _, ok := reg.Get(id); !ok {
			http.Error(w, "unknown node", http.StatusNotFound)
			return
		}
		q := getRPCQueue(id)
		ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
		defer cancel()
		select {
		case req := <-q:
			transport.WriteJSON(w, http.StatusOK, req)
		case <-ctx.Done():
			w.WriteHeader(http.StatusNoContent)
		case <-r.Context().Done():
			return
		}
	})

	r.Post("/api/nodes/{id}/rpc/reply", func(w http.ResponseWriter, r *http.Request) {
		var resp transport.ControlRPCResponse
		if err := transport.ReadJSON(r, &resp); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		resolveRPCWaiter(resp)
		transport.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})

	// Real-time SSE stream for task progress chunks & terminal result.
	r.Get("/api/events/{task_id}", handleTaskEventsSSE)
}

type sseEvent struct {
	Kind string
	Data []byte
}

var (
	sseMu   sync.Mutex
	sseSubs = map[string]map[chan sseEvent]struct{}{}
)

func subscribeTaskSSE(taskID string) (chan sseEvent, func()) {
	ch := make(chan sseEvent, 64)
	sseMu.Lock()
	if sseSubs[taskID] == nil {
		sseSubs[taskID] = map[chan sseEvent]struct{}{}
	}
	sseSubs[taskID][ch] = struct{}{}
	sseMu.Unlock()
	return ch, func() {
		sseMu.Lock()
		if subs := sseSubs[taskID]; subs != nil {
			delete(subs, ch)
			if len(subs) == 0 {
				delete(sseSubs, taskID)
			}
		}
		sseMu.Unlock()
	}
}

func publishTaskProgress(taskID, text string, offset int) {
	if taskID == "" || text == "" {
		return
	}
	b, _ := json.Marshal(map[string]any{
		"task_id": taskID,
		"text":    text,
		"offset":  offset,
	})
	publishSSE(taskID, sseEvent{Kind: "progress", Data: b})
}

func publishTaskResult(taskID string, res transport.ResultRequest) {
	if taskID == "" {
		return
	}
	b, _ := json.Marshal(res)
	publishSSE(taskID, sseEvent{Kind: "result", Data: b})
}

func publishSSE(taskID string, ev sseEvent) {
	sseMu.Lock()
	subs := sseSubs[taskID]
	targets := make([]chan sseEvent, 0, len(subs))
	for ch := range subs {
		targets = append(targets, ch)
	}
	sseMu.Unlock()
	for _, ch := range targets {
		select {
		case ch <- ev:
		default:
		}
	}
}

func handleTaskEventsSSE(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "task_id")
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	off := 0
	if raw := strings.TrimSpace(r.URL.Query().Get("offset")); raw != "" {
		if n, err := parseLimit(raw); err == nil {
			off = n
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	ch, unsub := subscribeTaskSSE(id)
	defer unsub()

	// Replay any buffered progress and check if result is already available.
	rmu.Lock()
	full := progress[id]
	base := progressBase[id]
	sr, hasResult := results[id]
	rmu.Unlock()

	if text, next := progressWindow(full, base, off); text != "" {
		b, _ := json.Marshal(map[string]any{"task_id": id, "text": text, "offset": next})
		fmt.Fprintf(w, "event: progress\ndata: %s\n\n", b)
		flusher.Flush()
	}
	if hasResult {
		b, _ := json.Marshal(sr.res)
		fmt.Fprintf(w, "event: result\ndata: %s\n\n", b)
		flusher.Flush()
		return
	}

	keepAlive := time.NewTicker(15 * time.Second)
	defer keepAlive.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Kind, ev.Data)
			flusher.Flush()
			if ev.Kind == "result" {
				return
			}
		case <-keepAlive.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		}
	}
}
