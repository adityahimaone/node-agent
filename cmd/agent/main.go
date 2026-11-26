package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"node-agent/internal/conversation"
	"node-agent/internal/heartbeat"
	"node-agent/internal/transport"
)

// httpClient is shared by register/heartbeat/progress posts. The old code used
// http.Post (= http.DefaultClient, no timeout) — if the tailnet stalls
// (Mac sleep/wake, wifi switch) those calls could hang forever with no
// retry, silently killing the heartbeat goroutine or the result post.
var httpClient = &http.Client{Timeout: 10 * time.Second}

// resultClient is used for uploading job results, which may include multi-megabyte
// executor transcripts that need more than 10s over a tailnet/DERP relay.
var resultClient = &http.Client{Timeout: 30 * time.Second}

// pollClient is separate because long-poll intentionally blocks up to ~25s
// server-side; give it a bit of headroom instead of sharing the 10s client.
var pollClient = &http.Client{Timeout: 30 * time.Second}

var agentToken = os.Getenv("NODE_AGENT_TOKEN")

var dshWorkspaceMu sync.Mutex

type dshWorkspaceStorage struct {
	Unit   map[string]any `json:"unit"`
	Global map[string]any `json:"global"`
	Tables struct {
		Workspaces map[string]dshWorkspace `json:"workspaces"`
	} `json:"tables"`
}

type dshWorkspace struct {
	Path       string   `json:"path"`
	Title      string   `json:"title"`
	SessionIDs []string `json:"sessionIds"`
	CreatedAt  string   `json:"createdAt"`
	UpdatedAt  string   `json:"updatedAt"`
}

// busy tracks real job state. The previous heartbeatLoop hardcoded
// Status:"idle" on every tick regardless of whether a job was running,
// so a long-running hermes/codex job could get reported as idle mid-flight.
var busy int32
var dshSessionLocks sync.Map // session ID -> *sync.Mutex

func runExclusiveJob(job transport.DispatchRequest, onProgress func(string, string)) (string, bool, string) {
	return runExclusiveJobWithSink(job, onProgress, nil)
}

func runExclusiveJobWithSink(job transport.DispatchRequest, onProgress func(string, string), chunkSink func(string)) (string, bool, string) {
	if strings.EqualFold(strings.TrimSpace(job.Executor), "dsh") && strings.TrimSpace(job.DSHSessionID) != "" {
		value, _ := dshSessionLocks.LoadOrStore(job.DSHSessionID, &sync.Mutex{})
		lock := value.(*sync.Mutex)
		lock.Lock()
		defer lock.Unlock()
	}
	return runJobWithProgressAndSink(job, onProgress, chunkSink)
}

func main() {
	server := os.Getenv("NODE_AGENT_SERVER")
	if server == "" {
		server = "http://100.64.0.1:8788"
	}
	nodeID := os.Getenv("NODE_AGENT_ID")
	if nodeID == "" {
		h, _ := os.Hostname()
		if h == "" {
			h = "mac"
		}
		// normalize: adityas-macbook-pro -> mac, aditya-rtx -> windows
		if len(h) > 3 && h[:6] == "aditya" {
			if contains(h, "macbook") {
				nodeID = "mac"
			} else {
				nodeID = "windows"
			}
		} else {
			nodeID = h
		}
	}
	if agentToken == "" {
		log.Printf("WARNING: NODE_AGENT_TOKEN is not set — requests to %s will be unauthenticated", server)
	}
	fmt.Printf("node-agent %s -> %s\n", nodeID, server)

	wsPaths := loadWorkspaces()
	executors, versions := detectExecutors()

	// registerNow re-probes every tool version and re-registers from scratch.
	// This is the agent's half of the Overview's "ping all versions" button:
	// the server answers a heartbeat with refresh=true and this runs, so a
	// version never has to go stale until the next agent restart. The
	// poll-404 path uses it too, because a server that lost its registry
	// should get fresh versions back, not the snapshot taken at boot.
	registerNow := func() error {
		execs, vers := detectExecutors()
		ws := loadWorkspaces()
		return postJSON(server+"/api/nodes/register", transport.RegisterRequest{NodeID: nodeID, Hostname: hostname(), Version: "0.3.0", Workspaces: ws, Executors: execs, Versions: vers, Transports: []string{"http"}})
	}
	register := registerNow
	transportMode := strings.ToLower(strings.TrimSpace(os.Getenv("NODE_AGENT_TRANSPORT")))
	if transportMode == "" {
		transportMode = "auto"
	}
	grpcTarget := os.Getenv("NODE_AGENT_GRPC_TARGET")
	if transportMode == "grpc" {
		backoff := 1 * time.Second
		for {
			execs, vers := detectExecutors()
			ws := loadWorkspaces()
			if err := runGRPC(server, grpcTarget, nodeID, ws, execs, vers); err != nil {
				log.Printf("grpc transport disconnected (%v); reconnecting in %s", err, backoff)
				time.Sleep(backoff)
				if backoff < 15*time.Second {
					backoff *= 2
				}
				continue
			}
			backoff = 1 * time.Second
		}
	}
	if transportMode == "auto" && grpcTarget != "" {
		if err := runGRPC(server, grpcTarget, nodeID, wsPaths, executors, versions); err == nil {
			return
		} else {
			log.Printf("grpc unavailable, falling back to HTTP: %v", err)
		}
	}
	if err := postJSON(server+"/api/nodes/register", transport.RegisterRequest{NodeID: nodeID, Hostname: hostname(), Version: "0.3.0", Workspaces: wsPaths, Executors: executors, Versions: versions, Transports: []string{"http"}}); err != nil {
		log.Fatalf("register: %v", err)
	}
	log.Printf("registered %s transport=http workspaces=%v", nodeID, wsPaths)

	go heartbeatLoop(server, nodeID, registerNow)
	go pollRPCLoop(context.Background(), server, nodeID)

	for {
		req, _ := http.NewRequest("GET", server+"/api/nodes/"+nodeID+"/poll", nil)
		if agentToken != "" {
			req.Header.Set("X-Node-Agent-Token", agentToken)
		}
		resp, err := pollClient.Do(req)
		if err != nil {
			log.Printf("poll err: %v", err)
			time.Sleep(2 * time.Second)
			continue
		}
		if resp.StatusCode == 204 {
			resp.Body.Close()
			continue
		}
		if resp.StatusCode == 404 {
			// server restarted / lost state — re-register then keep polling
			resp.Body.Close()
			if rerr := register(); rerr != nil {
				log.Printf("re-register: %v", rerr)
				time.Sleep(2 * time.Second)
			}
			continue
		}
		if resp.StatusCode != 200 {
			b := readAll(resp)
			log.Printf("poll %d: %s", resp.StatusCode, string(b))
			resp.Body.Close()
			time.Sleep(2 * time.Second)
			continue
		}
		var job transport.DispatchRequest
		if err := json.NewDecoder(resp.Body).Decode(&job); err != nil {
			log.Printf("decode: %v", err)
			resp.Body.Close()
			continue
		}
		resp.Body.Close()
		log.Printf("job %s ws=%s msg=%.80s", job.TaskID, job.Workspace, job.Message)

		atomic.StoreInt32(&busy, 1)
		_ = postJSON(server+"/api/nodes/"+nodeID+"/heartbeat", transport.HeartbeatRequest{NodeID: nodeID, Status: "busy"})
		start := time.Now()
		// Phase markers are telemetry, not results: queue them and let a
		// background goroutine deliver, so the job does not pay a control-plane
		// round trip per marker. Close before posting the result so the last
		// markers land before the terminal state.
		emitter := newEventEmitter(func(chunk string) {
			_ = postJSON(server+"/api/nodes/progress", transport.ProgressRequest{TaskID: job.TaskID, Chunk: chunk})
		})
		output, ok, errStr := runExclusiveJob(job, func(phase, message string) {
			marker, _ := json.Marshal(map[string]string{"phase": phase, "label": message})
			emitter.Emit("HERMES_EVENT: " + string(marker) + "\n")
		})
		dur := time.Since(start).Milliseconds()
		atomic.StoreInt32(&busy, 0)
		emitter.Close()

		res := dshResult(job, output, ok, errStr, dur)
		if err := postResult(server+"/api/nodes/"+nodeID+"/result", res); err != nil {
			log.Printf("result post err: %v", err)
		}
		_ = postJSON(server+"/api/nodes/"+nodeID+"/heartbeat", transport.HeartbeatRequest{NodeID: nodeID, Status: "idle"})
	}
}

func heartbeatLoop(server, nodeID string, reRegister func() error) {
	dshCache := heartbeat.NewDSHProbeCache(60 * time.Second)
	prober := newModelProber()
	// want survives the loop body: the payload for a wanted catalog rides the
	// NEXT beat, and the beat after a request is brought forward so the create
	// task modal does not sit on a 15 s "fetching models" spinner.
	var want []string
	wait := heartbeatInterval
	for {
		time.Sleep(wait)
		status := "idle"
		if atomic.LoadInt32(&busy) == 1 {
			status = "busy"
		}
		var dsh *heartbeat.DSHHealth
		if dshBin, _ := exec.LookPath("dsh"); dshBin != "" {
			h := dshCache.Get(dshBin)
			dsh = &h
		}
		summaries, payloads := prober.beat(want)
		if len(want) > 0 {
			keys := make([]string, 0, len(payloads))
			for k := range payloads {
				keys = append(keys, k)
			}
			log.Printf("models: asked for %v, sending %v", want, keys)
		}
		resp, err := heartbeatOnce(server, nodeID, status, dsh, summaries, payloads)
		if err != nil {
			wait = heartbeatInterval
			continue
		}
		want = resp.WantModels
		wait = heartbeatInterval
		if len(want) > 0 {
			wait = 300 * time.Millisecond
		}
		if resp.Refresh && reRegister != nil {
			if err := reRegister(); err != nil {
				log.Printf("refresh re-register: %v", err)
			} else {
				log.Printf("refresh: re-probed versions and re-registered %s", nodeID)
			}
		}
	}
}

// heartbeatInterval is how often a worker reports liveness. It also bounds how
// long the Overview's "ping all versions" takes to reach a worker, because the
// refresh request is delivered on the heartbeat response. A variable so tests
// do not wait it out.
var heartbeatInterval = 15 * time.Second

// heartbeatOnce posts one heartbeat and reports whether the server asked for a
// version re-probe. Only a literal JSON `refresh: true` counts: an older
// server answers `{"status":"ok"}` (and some middleboxes answer HTML), and
// re-registering on an unparsable body would hammer the control plane.
func heartbeatOnce(server, nodeID, status string, dsh *heartbeat.DSHHealth, sums map[string]heartbeat.ModelSummary, payloads map[string]heartbeat.ModelCatalog) (transport.HeartbeatResponse, error) {
	body, err := postJSONBody(server+"/api/nodes/"+nodeID+"/heartbeat", transport.HeartbeatRequest{
		NodeID:         nodeID,
		Status:         status,
		DSHHealth:      dsh,
		ModelSummaries: sums,
		ModelPayloads:  payloads,
	})
	var resp transport.HeartbeatResponse
	if err != nil {
		return resp, err
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return resp, nil
	}
	// An older server answers {"status":"ok"} and some middleboxes answer HTML;
	// a body we cannot parse must not be read as a request.
	if err := json.Unmarshal(body, &resp); err != nil {
		return transport.HeartbeatResponse{}, nil
	}
	return resp, nil
}

func contains(s, sub string) bool { return bytes.Contains([]byte(s), []byte(sub)) }

func runGRPC(server, target, nodeID string, wsPaths, executors []string, versions map[string]string) error {
	if target == "" {
		return fmt.Errorf("NODE_AGENT_GRPC_TARGET is empty")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := grpc.DialContext(ctx, target, grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithDefaultCallOptions(grpc.ForceCodec(transport.Codec{})))
	if err != nil {
		return fmt.Errorf("grpc connect: %w", err)
	}
	defer conn.Close()
	streamCtx := context.Background()
	if agentToken != "" {
		streamCtx = metadata.NewOutgoingContext(streamCtx, metadata.Pairs("x-node-agent-token", agentToken))
	}
	stream, err := transport.NewNodeAgentServiceClient(conn).Connect(streamCtx)
	if err != nil {
		return fmt.Errorf("grpc stream: %w", err)
	}
	var sendMu sync.Mutex
	send := func(frame *transport.WorkerFrame) error {
		sendMu.Lock()
		defer sendMu.Unlock()
		return stream.Send(frame)
	}
	if err := send(&transport.WorkerFrame{Register: &transport.RegisterFrame{NodeID: nodeID, Hostname: hostname(), Version: "0.3.0", Workspaces: wsPaths, Executors: executors, Versions: versions, Transports: []string{"grpc", "http"}}}); err != nil {
		return fmt.Errorf("grpc register: %w", err)
	}
	wantCh := make(chan []string, 4)
	go func() {
		dshCache := heartbeat.NewDSHProbeCache(60 * time.Second)
		prober := newModelProber()
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		sendBeat := func(want []string) error {
			status := "idle"
			if atomic.LoadInt32(&busy) == 1 {
				status = "busy"
			}
			var dsh *heartbeat.DSHHealth
			if dshBin, _ := exec.LookPath("dsh"); dshBin != "" {
				h := dshCache.Get(dshBin)
				dsh = &h
			}
			sums, payloads := prober.beat(want)
			return send(&transport.WorkerFrame{Heartbeat: &transport.HeartbeatFrame{
				NodeID:         nodeID,
				Status:         status,
				DSHHealth:      dsh,
				ModelSummaries: sums,
				ModelPayloads:  payloads,
			}})
		}
		for {
			select {
			case <-ticker.C:
				if err := sendBeat(nil); err != nil {
					return
				}
			case want := <-wantCh:
				time.Sleep(150 * time.Millisecond)
				if err := sendBeat(want); err != nil {
					return
				}
			}
		}
	}()
	ack, err := stream.Recv()
	if err != nil || ack.RegisterAck == nil {
		return fmt.Errorf("grpc register ack: %w", err)
	}
	log.Printf("registered %s transport=grpc session=%s target=%s (http fallback=%s)", nodeID, ack.RegisterAck.SessionID, target, server)
	for {
		frame, err := stream.Recv()
		if err != nil {
			return fmt.Errorf("grpc receive: %w", err)
		}
		if frame.HeartbeatAck != nil {
			if frame.HeartbeatAck.Refresh {
				execs, vers := detectExecutors()
				ws := loadWorkspaces()
				_ = send(&transport.WorkerFrame{Register: &transport.RegisterFrame{NodeID: nodeID, Hostname: hostname(), Version: "0.3.0", Workspaces: ws, Executors: execs, Versions: vers, Transports: []string{"grpc", "http"}}})
			}
			if len(frame.HeartbeatAck.WantModels) > 0 {
				select {
				case wantCh <- frame.HeartbeatAck.WantModels:
				default:
				}
			}
		}
		if frame.ControlRPC != nil {
			go func(rpcReq transport.ControlRPCRequest) {
				reply := executeControlRPC(rpcReq)
				if err := send(&transport.WorkerFrame{ControlRPCReply: &reply}); err != nil {
					log.Printf("grpc control rpc reply: %v", err)
				}
			}(*frame.ControlRPC)
		}
		if frame.DispatchJob == nil {
			continue
		}
		job := frame.DispatchJob
		atomic.StoreInt32(&busy, 1)
		_ = send(&transport.WorkerFrame{Heartbeat: &transport.HeartbeatFrame{NodeID: nodeID, Status: "busy"}})
		if err := send(&transport.WorkerFrame{JobAck: &transport.JobAck{DeliveryID: job.DeliveryID, Accepted: true}}); err != nil {
			return err
		}
		start := time.Now()
		output, ok, errStr := runExclusiveJobWithSink(transport.DispatchRequest{TaskID: job.TaskID, Board: job.Board, Message: job.Message, Workspace: job.Workspace, Model: job.Model, Effort: job.Effort, Provider: job.Provider, Executor: job.Executor, Command: job.Command, Spawn: job.Spawn, ExecutionMode: job.ExecutionMode, NoRTK: job.NoRTK, MaxIterations: job.MaxIterations, Acceptance: job.Acceptance, PrequestNote: job.PrequestNote, DSHSessionID: job.DSHSessionID, DSHWorkspaceID: job.DSHWorkspaceID, DSHPermissionMode: job.DSHPermissionMode, CommandCodeMode: job.CommandCodeMode, HarnessKind: job.HarnessKind, CommandCodeSessionID: job.CommandCodeSessionID, OMPSessionID: job.OMPSessionID, ClaudeSessionID: job.ClaudeSessionID, AgySessionID: job.AgySessionID, LastTurnSeq: job.LastTurnSeq, LastCommentID: job.LastCommentID, RunID: job.RunID, SessionContinuation: job.SessionContinuation, ConversationID: job.ConversationID, AppendOnly: job.AppendOnly, ContextWindow: job.ContextWindow, TimeoutS: job.TimeoutS}, func(phase, message string) {
			if err := send(&transport.WorkerFrame{JobProgress: &transport.JobProgress{DeliveryID: job.DeliveryID, TaskID: job.TaskID, Phase: phase, Message: message}}); err != nil {
				log.Printf("progress send: %v", err)
			}
		}, func(chunk string) {
			if chunk == "" {
				return
			}
			if err := send(&transport.WorkerFrame{JobProgress: &transport.JobProgress{DeliveryID: job.DeliveryID, TaskID: job.TaskID, Chunk: chunk}}); err != nil {
				log.Printf("progress chunk send: %v", err)
			}
		})
		dur := time.Since(start).Milliseconds()
		atomic.StoreInt32(&busy, 0)
		// Executor and the harness session fields must survive into the result or a
		// continuation cannot prove which session it belongs to.
		res := dshResult(transport.DispatchRequest{TaskID: job.TaskID, Executor: job.Executor, DSHSessionID: job.DSHSessionID, DSHWorkspaceID: job.DSHWorkspaceID, CommandCodeSessionID: job.CommandCodeSessionID, OMPSessionID: job.OMPSessionID, ClaudeSessionID: job.ClaudeSessionID, AgySessionID: job.AgySessionID, LastTurnSeq: job.LastTurnSeq}, output, ok, errStr, dur)
		if err := send(&transport.WorkerFrame{JobResult: &transport.JobResult{DeliveryID: job.DeliveryID, TaskID: res.TaskID, Success: res.Success, Output: res.Output, Error: res.Error, DurationMs: res.DurationMs, DSHSessionID: res.DSHSessionID, DSHWorkspaceID: res.DSHWorkspaceID, CommandCodeSessionID: res.CommandCodeSessionID, OMPSessionID: res.OMPSessionID, ClaudeSessionID: res.ClaudeSessionID, AgySessionID: res.AgySessionID, LastTurnSeq: res.LastTurnSeq}}); err != nil {
			return err
		}
		_ = send(&transport.WorkerFrame{Heartbeat: &transport.HeartbeatFrame{NodeID: nodeID, Status: "idle"}})
	}
}
func hostname() string {
	h, _ := os.Hostname()
	if h == "" {
		return "unknown"
	}
	return h
}
func loadWorkspaces() []string {
	f, err := os.ReadFile(os.ExpandEnv("$HOME/.hermes/workspaces.json"))
	if err != nil {
		return nil
	}
	var data struct {
		Workspaces []struct {
			Path string `json:"path"`
		} `json:"workspaces"`
	}
	if err := json.Unmarshal(f, &data); err != nil {
		return nil
	}
	out := make([]string, 0, len(data.Workspaces))
	for _, w := range data.Workspaces {
		out = append(out, w.Path)
	}
	return out
}

// eventEmitter forwards job progress markers to the control plane without
// blocking the job that produced them.
//
// Each emit used to be a synchronous postJSON, so a job spent a full
// control-plane round trip per phase marker (~65ms Mac->VPS over a DERP
// relay) purely to report progress, serializing telemetry with real work.
// Emits now queue and drain on a background goroutine.
//
// Ordering is preserved: markers are delivered by a single drainer goroutine
// in enqueue order, so the streamed log the UI replays stays sequential.
// Close waits for the queue to drain, so the final markers are never lost
// before the result is posted.
type eventEmitter struct {
	mu     sync.Mutex
	queue  []string
	closed bool
	done   chan struct{}
	wg     sync.WaitGroup
	post   func(chunk string)
}

func newEventEmitter(post func(chunk string)) *eventEmitter {
	e := &eventEmitter{done: make(chan struct{}), post: post}
	e.wg.Add(1)
	go e.drain()
	return e
}

// Emit queues a chunk. It never blocks on the network.
func (e *eventEmitter) Emit(chunk string) {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return
	}
	e.queue = append(e.queue, chunk)
	e.mu.Unlock()
}

func (e *eventEmitter) drain() {
	defer e.wg.Done()
	for {
		e.mu.Lock()
		if len(e.queue) == 0 {
			closed := e.closed
			e.mu.Unlock()
			if closed {
				close(e.done)
				return
			}
			// Idle: wait for work instead of spinning.
			time.Sleep(5 * time.Millisecond)
			continue
		}
		chunk := e.queue[0]
		e.queue = e.queue[1:]
		e.mu.Unlock()
		e.post(chunk)
	}
}

// Close stops accepting chunks and blocks until everything queued is delivered.
func (e *eventEmitter) Close() {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		<-e.done
		return
	}
	e.closed = true
	e.mu.Unlock()
	<-e.done
	e.wg.Wait()
}

func postJSON(url string, v any) error {
	_, err := postJSONBody(url, v)
	return err
}

func postJSONWithClient(client *http.Client, url string, v any) ([]byte, error) {
	b, _ := json.Marshal(v)
	req, err := http.NewRequest("POST", url, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if agentToken != "" {
		req.Header.Set("X-Node-Agent-Token", agentToken)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		bb := readAll(resp)
		return nil, fmt.Errorf("%d %s", resp.StatusCode, string(bb))
	}
	return readAll(resp), nil
}

// postJSONBody is postJSON plus the response body. The heartbeat needs the
// body (it carries the re-probe request); every other caller ignores it.
func postJSONBody(url string, v any) ([]byte, error) {
	return postJSONWithClient(httpClient, url, v)
}

// resultPostBackoff is the pause between result-delivery
// attempts. A variable so tests do not wait out the production
// delay.
var resultPostBackoff = 2 * time.Second

// postResult delivers a job's result with retries. The result
// post is the one call whose loss costs a full re-run — the
// control plane waits out the job timeout before trying again —
// so a tailnet blip must not drop it.
func postResult(url string, v any) error {
	var err error
	for attempt := 1; attempt <= 3; attempt++ {
		if _, err = postJSONWithClient(resultClient, url, v); err == nil {
			return nil
		}
		log.Printf("result post err (attempt %d/3): %v", attempt, err)
		if attempt < 3 {
			time.Sleep(resultPostBackoff)
		}
	}
	return err
}

func readAll(r *http.Response) []byte { defer r.Body.Close(); b, _ := bytesReadAll(r); return b }
func bytesReadAll(r *http.Response) ([]byte, error) {
	buf := new(bytes.Buffer)
	_, e := buf.ReadFrom(r.Body)
	return buf.Bytes(), e
}

// jobTimeout caps how long a single dispatched job may run. Previously
// exec.Command had no deadline at all: a hung `hermes chat` or `codex exec`
// call would wedge the agent's single poll loop forever (no new jobs, no
// heartbeat status change) with no way to recover except killing the process
// by hand. Override with NODE_AGENT_JOB_TIMEOUT (seconds).
func jobTimeout() time.Duration {
	// Keep this in sync with the control plane's RemoteJobTimeout default.
	secs := 600
	if v := os.Getenv("NODE_AGENT_JOB_TIMEOUT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			secs = n
		}
	}
	return time.Duration(secs) * time.Second
}

func agenticJobTimeout() time.Duration {
	secs := 1200
	if v := os.Getenv("NODE_AGENT_SHELL_AGENTIC_TIMEOUT"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			secs = n
		}
	}
	return time.Duration(secs) * time.Second
}

// jobDeadline resolves how long this job may run: the per-dispatch override when
// the control plane sent one, otherwise the executor's default.
//
// The override is clamped so a bad or hostile value cannot produce a deadline
// measured in years, and cannot shorten a job below a floor that would kill
// every legitimate run.
func jobDeadlineFor(job transport.DispatchRequest, agentic bool) time.Duration {
	def := jobTimeout()
	if agentic {
		def = agenticJobTimeout()
	}
	if job.TimeoutS <= 0 {
		return def
	}
	d := time.Duration(job.TimeoutS) * time.Second
	if d < minJobTimeout {
		return def
	}
	if d > maxJobTimeout {
		return maxJobTimeout
	}
	return d
}

const (
	// A run shorter than this is not a run; something in the chain is broken.
	minJobTimeout = 60 * time.Second
	// An upper clamp, so a mistyped timeout cannot pin a node's single poll loop
	// to a job that will outlive the control plane's patience for it.
	maxJobTimeout = 6 * time.Hour
)

var convStore *conversation.Store

func initConvStore() error {
	if convStore != nil {
		return nil
	}
	home := os.Getenv("HOME")
	if home == "" {
		home = os.TempDir()
	}
	s, err := conversation.NewStore(home)
	if err != nil {
		return err
	}
	convStore = s
	return nil
}

// resolveConversation returns the conversation id to use for this job. If the
// job carries an explicit ConversationID, it is used. Otherwise the store picks
// the most recent conversation for the workspace+executor, creating one when
// none exists. When AppendOnly is false, the conversation history is cleared
// before this message so the prompt starts fresh.
func resolveConversation(job transport.DispatchRequest) (string, error) {
	if err := initConvStore(); err != nil {
		return "", err
	}
	if job.ConversationID != "" {
		if !job.AppendOnly {
			if err := convStore.ResetConversation(job.ConversationID); err != nil {
				return "", err
			}
		}
		return job.ConversationID, nil
	}
	exec := strings.ToLower(strings.TrimSpace(job.Executor))
	if exec == "" || exec == "auto" {
		exec = "hermes"
	}
	id, err := convStore.EnsureConversation(job.Workspace, exec)
	if err != nil {
		return "", err
	}
	// Empty ConversationID means persistent workspace chat. Keep history by
	// default; reset is explicit through a supplied ConversationID plus
	// append_only=false.
	return id, nil
}

func runJob(job transport.DispatchRequest) (output string, ok bool, errStr string) {
	return runJobWithProgress(job, nil)
}

func runJobWithProgress(job transport.DispatchRequest, onProgress func(string, string)) (output string, ok bool, errStr string) {
	return runJobWithProgressAndSink(job, onProgress, nil)
}

func runJobWithProgressAndSink(job transport.DispatchRequest, onProgress func(string, string), chunkSink func(string)) (output string, ok bool, errStr string) {
	maxDSHConflictRetries := 30
	if raw := strings.TrimSpace(os.Getenv("NODE_AGENT_DSH_CONFLICT_RETRIES")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 {
			maxDSHConflictRetries = parsed
		}
	}
	conflictRetryDelay := 1 * time.Second
	if raw := strings.TrimSpace(os.Getenv("NODE_AGENT_DSH_CONFLICT_DELAY_MS")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed >= 0 {
			conflictRetryDelay = time.Duration(parsed) * time.Millisecond
		}
	}
	for attempt := 0; ; attempt++ {
		output, ok, errStr = runJobWithProgressAttemptWithSink(job, onProgress, chunkSink)
		if !strings.HasPrefix(errStr, "dsh_session_conflict_retry:") {
			return output, ok, errStr
		}
		if attempt >= maxDSHConflictRetries {
			return output, false, "dsh_session_conflict: " + strings.TrimPrefix(errStr, "dsh_session_conflict_retry: ")
		}
		// DSH write handles can outlive a short-lived CLI process. Retry same
		// session only; never clear ID or create a new session.
		time.Sleep(conflictRetryDelay)
	}
}

func runJobWithProgressAttempt(job transport.DispatchRequest, onProgress func(string, string)) (output string, ok bool, errStr string) {
	return runJobWithProgressAttemptWithSink(job, onProgress, nil)
}

func runJobWithProgressAttemptWithSink(job transport.DispatchRequest, onProgress func(string, string), chunkSink func(string)) (output string, ok bool, errStr string) {
	emit := func(phase, message string) {
		if onProgress != nil {
			onProgress(phase, message)
		}
	}
	emit("job_started", "Starting remote agent")
	ws := job.Workspace
	if ws == "" {
		ws = os.ExpandEnv("$HOME")
	}
	if _, err := os.Stat(ws); err != nil {
		return "", false, fmt.Sprintf("workspace not found: %s", ws)
	}
	tmpDir := filepath.Join(os.TempDir(), "node-agent-"+job.TaskID)
	_ = os.MkdirAll(tmpDir, 0755)
	logFile := filepath.Join(tmpDir, "run.log")

	// Persistent chat: build prompt from conversation history when applicable.
	convID, convErr := resolveConversation(job)
	if convErr != nil {
		log.Printf("conversation resolve: %v (proceeding stateless)", convErr)
	}

	// AI executors receive project context. Shell is a direct terminal fast path:
	// no CodeGraph init, README/AGENTS injection, or Hermes session preamble.
	executor := strings.ToLower(strings.TrimSpace(job.Executor))
	if executor == "" {
		executor = "auto"
	}
	prompt := job.Message
	agentic := executor == "shell" && strings.EqualFold(strings.TrimSpace(job.ExecutionMode), "agentic")
	useShellPreflight := executor == "shell" && (agentic || os.Getenv("NODE_AGENT_SHELL_PREFLIGHT") == "1")
	var shellContext []string
	if executor != "shell" || useShellPreflight {
		cgStatus := ensureCodegraph(ws)
		emit("codegraph_preflight", "Checking workspace structure")
		prequest := ""
		if !job.SessionContinuation {
			prequest = readPrequest(ws, job.PrequestNote)
		}
		if executor != "shell" && (prequest != "" || cgStatus != "") {
			prompt = projectContextPrompt(job.Message, prequest, cgStatus, job.SessionContinuation)
		}
		if useShellPreflight {
			// Shell receives context through environment, never by mutating command text.
			// ponytail: expose via NODE_AGENT_* env; add when shell tasks need repo graph without prompt injection cost.
			shellContext = []string{"NODE_AGENT_CODEGRAPH_STATUS=" + cgStatus}
			if prequest != "" {
				shellContext = append(shellContext, "NODE_AGENT_PREQUEST="+prequest)
			}
			if agentic {
				prompt = prequest + "\n\n[" + cgStatus + "]\n\nTask:\n" + job.Message
			}
		}
	}

	jobDeadline := jobDeadlineFor(job, agentic)
	if agentic {
		job.Message = prompt
	}
	// Point the run at its artifact directory so anything it produces is
	// uploaded with the result. Set per job and cleared afterwards, because the
	// agent handles one job at a time.
	if dir := jobArtifactDir(job); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Printf("artifact dir %s: %v", dir, err)
		}
		if os.Getenv("NODE_AGENT_JOB_ARTIFACT_DIR") != dir {
			// Defer rather than unset now: dshResult runs after this function
			// returns and reads it.
			defer os.Setenv("NODE_AGENT_JOB_ARTIFACT_DIR", dir)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), jobDeadline)
	defer cancel()
	if executor == "shell" && strings.EqualFold(strings.TrimSpace(job.ExecutionMode), "agentic") {
		return runAgenticShellJob(job, ws, ctx, emit)
	}
	if job.Spawn != nil || executor == "exec" {
		return runSpawnSpecJob(ctx, job, ws, jobDeadline, emit, chunkSink)
	}

	// Windows has no bash — WSL's bash lacks most coreutils and breaks
	// chdir to Windows paths. Use cmd /c there, bash -lc elsewhere.
	shell, shellFlag := "bash", "-lc"
	if runtime.GOOS == "windows" {
		shell, shellFlag = "cmd", "/c"
	}

	var cmd *exec.Cmd
	var resolvedBin string
	var resolvedArgs []string
	var resolvedEnv []string

	switch executor {
	case "shell":
		command := job.Command
		if strings.TrimSpace(command) == "" {
			return "", false, "shell executor requires command"
		}
		resolvedBin = shell
		if job.NoRTK {
			resolvedArgs = []string{shellFlag, command}
		} else {
			resolvedArgs = []string{shellFlag, rewriteShellCmd(command)}
		}
		cmd = exec.CommandContext(ctx, resolvedBin, resolvedArgs...)
		if useShellPreflight {
			cmd.Env = append(os.Environ(), shellContext...)
		}
	case "hermes":
		bin := findBin("hermes")
		if bin == "" {
			return "", false, "executor_unavailable: hermes"
		}
		resolvedBin = bin
		resolvedArgs = []string{"chat", "-q"}
		resolvedEnv = append(os.Environ(), "HERMES_WORKSPACE="+ws)
		hermesPrompt := prompt
		if convErr == nil && convID != "" {
			ctxMsgs, err := convStore.GetContext(convID, job.ContextWindow)
			if err == nil && len(ctxMsgs) > 0 {
				hermesPrompt = conversation.BuildPrompt(ctxMsgs, prompt)
			}
		}
		cmd = commandFor(ctx, bin, "chat", "-q", hermesPrompt)
		cmd.Env = resolvedEnv
	case "codex":
		bin := findBin("codex")
		if bin == "" {
			return "", false, "executor_unavailable: codex"
		}
		resolvedBin = bin
		resolvedBin = bin
		resolvedArgs = []string{"exec", "--dangerously-bypass-approvals-and-sandbox", "--skip-git-repo-check", "--color", "never"}
		cmd = commandFor(ctx, bin, append(resolvedArgs, prompt)...)
	case "dsh":
		bin := findBin("dsh")
		if bin == "" {
			return "", false, "dsh_unavailable: DeepSeek Harness (dsh) not installed or not on PATH"
		}
		if err := validateDSHBinary(bin); err != nil {
			return "", false, "dsh_unavailable: " + err.Error()
		}
		// Ensure the durable workspace record + id exist BEFORE dsh spawns, so
		// a first run lands in the Switchyard workspace (grouped) instead of
		// Ungrouped. The record is reused by canonical path; a GUI-created
		// workspace of the same path returns its existing id unchanged.
		if _, ensureErr := ensureDSHWorkspace(ws); ensureErr != nil {
			return "", false, "dsh_workspace_ensure_failed: " + ensureErr.Error()
		}
		resolvedBin = bin
		resolvedArgs = deepSeekHarnessArgs(job.DSHSessionID)
		// Sessions created before the worker had its own DSH_HOME live under
		// the user's ~/.dsh; adopt them so existing card continuations resolve.
		if strings.TrimSpace(job.DSHSessionID) != "" {
			adoptLegacyDSHSession(job.DSHSessionID, ws)
		}
		cmd = commandFor(ctx, bin, append(resolvedArgs, prompt)...)
		// launchd PATH omits Homebrew; dsh's shebang resolves node through env.
		cmd.Env = dshCommandEnv()
		// User-selected sandbox/approval preset. dsh-headless has no CLI flag for
		// it; the base patch reads DSH_PERMISSION_MODE. danger-full-access maps
		// approval to 'never', which is the only preset that runs unattended —
		// the headless bundle mounts no approval answerer, so 'ask' fails closed.
		permMode := strings.TrimSpace(job.DSHPermissionMode)
		if permMode == "" {
			permMode = "danger-full-access"
		}
		cmd.Env = dshEnvWithPermission(cmd.Env, permMode)
		cmd.Env = dshEnvWithModelAndEffort(cmd.Env, job.Provider, job.Model, job.Effort)
	case "commandcode":
		bin := commandCodeBin()
		if bin == "" {
			return "", false, "executor_unavailable: commandcode (cmd/cmdc)"
		}
		// Command Code needs Node >= 22. An old node (an nvm
		// default, a Volta pin) fails every run in ~140ms and
		// leaves the card blocked; repoint nvm to an installed
		// Node >= 22 when one exists, so the run proceeds.
		if note := ensureNodeForCommandCode(); note != "" {
			emit("node_preflight", note)
		}
		// A requested continuation must actually be honored. Silently starting a
		// fresh session would re-apply the same feedback to files the previous
		// turn already edited, so refuse instead of downgrading to a cold run.
		if job.SessionContinuation && strings.TrimSpace(job.CommandCodeSessionID) == "" {
			return "", false, "commandcode_session_missing: continuation requested but no session id was dispatched (worker/control-plane version mismatch?)"
		}
		resolvedBin = bin
		// JSON first so the result frame can prove session identity. A build that
		// predates the flag falls back to text; that run cannot prove continuity
		// and the control plane treats it as a first run.
		jsonOutput := true
		if cached, ok := commandCodeJSONCached(bin); ok {
			jsonOutput = cached
		}
		resolvedArgs = commandCodeArgs(job, jsonOutput)
		cmd = commandFor(ctx, bin, append(resolvedArgs, prompt)...)
		// The launcher is a node script on macOS; give it a PATH that has node.
		cmd.Env = nodeLauncherEnv()
	case "claude":
		if job.SessionContinuation && strings.TrimSpace(job.ClaudeSessionID) == "" {
			return "", false, "claude_session_missing: continuation requested but no session id was dispatched (worker/control-plane version mismatch?)"
		}
		bin := claudeBin()
		if bin == "" {
			return "", false, "executor_unavailable: claude (Claude Code CLI not installed or not on PATH)"
		}
		resolvedBin = bin
		resolvedArgs = claudeArgs(job)
		cmd = commandFor(ctx, bin, append(resolvedArgs, prompt)...)
	case "omp":
		bin := ompBin()
		if bin == "" {
			return "", false, "omp_unavailable: omp not installed or not on PATH"
		}
		// A requested continuation must actually be honored. Silently starting a
		// fresh session would re-apply the same feedback to files the previous
		// turn already edited, so refuse instead of downgrading to a cold run.
		if job.SessionContinuation && strings.TrimSpace(job.OMPSessionID) == "" {
			return "", false, "omp_session_missing: continuation requested but no session id was dispatched (worker/control-plane version mismatch?)"
		}
		resolvedBin = bin
		resolvedArgs = ompArgs(job)
		cmd = commandFor(ctx, bin, append(resolvedArgs, prompt)...)
	case "auto":
		// Auto prefers dsh (DeepSeek Harness) first for fast, session-continuous
		// execution, falling back to other installed CLI executors.
		if findBin("dsh") != "" {
			job.Executor = "dsh"
			return runJobWithProgress(job, onProgress)
		}
		if findBin("hermes") != "" {
			job.Executor = "hermes"
			return runJobWithProgress(job, onProgress)
		}
		if findBin("codex") != "" {
			job.Executor = "codex"
			return runJobWithProgress(job, onProgress)
		}
		if commandCodeBin() != "" {
			job.Executor = "commandcode"
			return runJobWithProgress(job, onProgress)
		}
		if ompBin() != "" {
			job.Executor = "omp"
			return runJobWithProgress(job, onProgress)
		}
		return "", false, "executor_unavailable: auto found no AI executor"
	default:
		return "", false, fmt.Sprintf("unknown executor %q", executor)
	}
	emit("executor_resolved", "Resolved executor: "+executor)
	cmd.Dir = ws
	emit("process_spawned", "Starting agent process")
	out, err := streamCommandWithSink(cmd, job.TaskID, chunkSink)
	emit("process_exited", "Agent process finished")
	// The preflight covers the common stale-node case, but node
	// can still resolve differently for the launcher than for the
	// probe. A Node-version failure is fixable: switch node and
	// rerun once with the same args before any other retry.
	if executor == "commandcode" && err != nil && nodeVersionTooOldOutput(string(out)) {
		if note := ensureNodeForCommandCode(); note != "" {
			emit("node_preflight", note)
		}
		retry := commandFor(ctx, resolvedBin, append(resolvedArgs, prompt)...)
		retry.Dir = ws
		retry.Env = nodeLauncherEnv()
		emit("process_spawned", "Retrying Command Code after Node switch")
		out, err = streamCommand(retry, job.TaskID)
	}
	// A build without --output-format json fails on the flag, not on the task.
	// Retry once in text mode; anything else keeps its original failure.
	if executor == "commandcode" && err != nil && commandCodeRejectsJSONOutput(out) {
		commandCodeRememberJSONSupport(resolvedBin, false)
		fallbackArgs := commandCodeArgs(job, false)
		resolvedArgs = fallbackArgs
		retry := commandFor(ctx, resolvedBin, append(fallbackArgs, prompt)...)
		retry.Dir = ws
		retry.Env = nodeLauncherEnv()
		emit("process_spawned", "Retrying Command Code without --output-format json")
		out, err = streamCommand(retry, job.TaskID)
	}
	if executor == "dsh" && strings.TrimSpace(job.DSHSessionID) != "" && dshSessionWriteHandleConflict(out) {
		// Never downgrade a continuation to a cold session. The control plane
		// binds result identity to the dispatched session and must reject a new ID.
		return string(out), false, "dsh_session_conflict_retry: existing session is owned by an active write handle"
	}
	// ponytail: shell caveman gated behind NODE_AGENT_SHELL_CAVEMAN=1; compress tail only when payload >8k and LLM path available
	if executor == "shell" && os.Getenv("NODE_AGENT_SHELL_CAVEMAN") == "1" {
		out = maybeCompressShellOutput(out)
	}

	// streamCommand persists every chunk before process completion. Keep final
	// provenance/result formatting unchanged; live UI reads persisted chunks.
	sessionID, sessionCWD := parseDeepSeekHarnessSessionEvent(out)
	// Command Code reports identity on the terminal result frame instead of a
	// session event; a text-mode fallback run simply yields no id.
	commandCodeSessionID, _, _ := parseCommandCodeResultEvent(out)
	if executor == "commandcode" && commandCodeSessionID == "" {
		commandCodeSessionID = strings.TrimSpace(job.CommandCodeSessionID)
	}
	// omp reports identity on whichever frame resolves the session, not on a
	// dedicated result frame. Scoped to the omp executor on purpose: its parser
	// accepts any frame carrying a sessionId, and Command Code frames carry one
	// too, so an unscoped call would stamp omp_session_id onto a commandcode run.
	ompSessionID := ""
	if executor == "omp" {
		ompSessionID = parseOmpSessionID(out)
		if ompSessionID == "" {
			ompSessionID = strings.TrimSpace(job.OMPSessionID)
		}
	}
	claudeSessionID := ""
	if executor == "claude" {
		claudeSessionID = parseClaudeResult(out).SessionID
		if claudeSessionID == "" {
			claudeSessionID = strings.TrimSpace(job.ClaudeSessionID)
		}
	}
	if executor == "dsh" && sessionID != "" && os.Getenv("NODE_AGENT_DSH_WORKSPACE_REGISTRATION") != "0" {
		if registrationErr := registerDeepSeekHarnessWorkspace(ws, sessionID); registrationErr != nil {
			return string(out), false, "dsh_workspace_registration_failed: " + registrationErr.Error()
		}
	}
	// The agent's private home keeps its lock off the daemon's, which means the
	// `dsh web` UI (~/.dsh only) cannot list agent sessions without a mirror.
	if executor == "dsh" && sessionID != "" && os.Getenv("NODE_AGENT_DSH_PUBLISH") != "0" {
		publishSessionToLegacyHome(sessionID, ws)
	}
	// Live-sync the session into the running daemon so the UI groups it under
	// the workspace immediately — no restart (watcher) needed. Best-effort:
	// a failure here must never abort an otherwise-finished dispatch.
	// Use a fresh context rather than the job ctx, which may already be expired.
	if executor == "dsh" && sessionID != "" {
		syncCtx, syncCancel := context.WithTimeout(context.Background(), 5*time.Second)
		if syncErr := syncDSHWebSession(syncCtx, sessionID, ws); syncErr != nil {
			log.Printf("dsh web sync (soft): %v", syncErr)
		}
		syncCancel()
	}

	// Provenance header: first line of every result proves which binary ran.
	provenance := fmt.Sprintf("provenance executor=%s requested=%s bin=%s args=%q ws=%s",
		executor, strings.ToLower(strings.TrimSpace(job.Executor)), resolvedBin, resolvedArgs, ws)
	if sessionID != "" {
		provenance += fmt.Sprintf(" dsh_session_id=%s dsh_session_cwd=%s", sessionID, sessionCWD)
	}
	if commandCodeSessionID != "" {
		provenance += fmt.Sprintf(" commandcode_session_id=%s", commandCodeSessionID)
	}
	if ompSessionID != "" {
		provenance += fmt.Sprintf(" omp_session_id=%s", ompSessionID)
	}
	if claudeSessionID != "" {
		provenance += fmt.Sprintf(" claude_session_id=%s", claudeSessionID)
	}
	// A successful JSON run must prove identity so the control plane can bind it.
	// A text-mode fallback legitimately cannot, and is treated as a first run.
	if executor == "commandcode" && commandCodeSessionID == "" && err == nil && commandCodeJSONOutputRequested(resolvedArgs) {
		return string(out), false, "commandcode_session_missing: headless --output-format json returned no result frame"
	}
	// omp always runs in --mode json, so a success without a session id means the
	// run never proved identity and the card must not be bound to a guessed id.
	if executor == "omp" && ompSessionID == "" && err == nil {
		return string(out), false, "omp_session_missing: headless --mode json returned no session id"
	}
	if executor == "claude" && claudeSessionID == "" && err == nil {
		return string(out), false, "claude_session_missing: headless --output-format json returned no session_id"
	}
	if executor == "dsh" && sessionID == "" && err == nil {
		return string(out), false, "dsh_session_missing: headless --json returned no session event"
	}
	if executor == "dsh" && sessionCWD != "" {
		canonicalWS, canonicalErr := filepath.EvalSymlinks(ws)
		canonicalCWD, cwdErr := filepath.EvalSymlinks(sessionCWD)
		if canonicalErr == nil && cwdErr == nil && canonicalWS != canonicalCWD {
			return string(out), false, fmt.Sprintf("dsh_workspace_mismatch: session cwd=%s workspace=%s", canonicalCWD, canonicalWS)
		}
	}
	proof := fmt.Sprintf("EXECUTOR_PROOF=%s", executor)
	out = append([]byte(provenance+"\n"), out...)
	out = append(out, []byte("\n"+proof+"\n"+provenance+"\n")...)

	_ = os.WriteFile(logFile, out, 0644)
	// Persist assistant response to conversation store when applicable.
	if convErr == nil && convID != "" {
		_ = convStore.AppendMessage(convID, "user", prompt)
		_ = convStore.AppendMessage(convID, "assistant", string(out))
	}
	if ctx.Err() == context.DeadlineExceeded {
		return string(out), false, fmt.Sprintf("node_agent_job_timeout: job timed out after %s", jobDeadline)
	}
	if err != nil {
		return string(out), false, err.Error()
	}
	return string(out), true, ""
}

func dshResult(job transport.DispatchRequest, output string, ok bool, errStr string, durationMs int64) transport.ResultRequest {
	result := transport.ResultRequest{TaskID: job.TaskID, Success: ok, Output: output, Error: errStr, DurationMs: durationMs, DSHSessionID: job.DSHSessionID, DSHWorkspaceID: job.DSHWorkspaceID, LastTurnSeq: job.LastTurnSeq, CommandCodeSessionID: job.CommandCodeSessionID, OMPSessionID: job.OMPSessionID, ClaudeSessionID: job.ClaudeSessionID}
	// Upload anything the run left in its artifact dir, so the control plane can
	// attach it to the card. Best-effort: a missing screenshot must not turn a
	// passing run into a failed one, so a failure here is logged, not fatal.
	result.Artifacts = uploadJobArtifacts(job)
	if job.Executor == "claude" {
		if sessionID := parseClaudeResult([]byte(output)).SessionID; sessionID != "" {
			result.ClaudeSessionID = sessionID
		}
		return result
	}
	if job.Executor == "omp" {
		// omp emits no turn counter, so LastTurnSeq stays nil and the control
		// plane falls back to its run-ownership fence.
		if sessionID := parseOmpSessionID([]byte(output)); sessionID != "" {
			result.OMPSessionID = sessionID
		}
		return result
	}
	if job.Executor == "commandcode" {
		// Command Code emits no turn counter, so LastTurnSeq stays nil and the
		// control plane falls back to its run-ownership fence.
		if sessionID, _, _ := parseCommandCodeResultEvent([]byte(output)); sessionID != "" {
			result.CommandCodeSessionID = sessionID
		}
		return result
	}
	if result.DSHWorkspaceID == "" && job.Executor == "dsh" {
		result.DSHWorkspaceID = dshWorkspaceID(job.Workspace)
	}
	if job.Executor != "dsh" {
		return result
	}
	if sessionID, _ := parseDeepSeekHarnessSessionEvent([]byte(output)); sessionID != "" {
		result.DSHSessionID = sessionID
	}
	if result.LastTurnSeq == nil {
		seq := int64(0)
		result.LastTurnSeq = &seq
	} else if ok {
		seq := *result.LastTurnSeq + 1
		result.LastTurnSeq = &seq
	}
	return result
}

func dshSessionWriteHandleConflict(output []byte) bool {
	text := strings.ToLower(string(output))
	return strings.Contains(text, "already owned by an active write handle") ||
		strings.Contains(text, "active write handle")
}

type shellPlan struct {
	Action  string `json:"action"` // run|complete|blocked|edit|create
	Command string `json:"command,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Phase   string `json:"phase,omitempty"` // discover|edit|verify
	Path    string `json:"path,omitempty"`
	OldStr  string `json:"old_str,omitempty"`
	NewStr  string `json:"new_str,omitempty"`
	Content string `json:"content,omitempty"`
}

const maxEditSize = 20 * 1024 // 20KB cap per str_replace field

// resolveInWorkspace joins a relative path to the workspace root and verifies
// it doesn't escape. Shared by edit/create actions and any future path ops.
func resolveInWorkspace(ws, relPath string) (string, error) {
	if filepath.IsAbs(relPath) {
		return "", fmt.Errorf("edit path must be relative to workspace, got absolute: %s", relPath)
	}
	absWs, err := filepath.Abs(ws)
	if err != nil {
		return "", fmt.Errorf("invalid workspace: %w", err)
	}
	target := filepath.Join(absWs, relPath)
	clean := filepath.Clean(target)
	if !strings.HasPrefix(clean, absWs+string(os.PathSeparator)) && clean != absWs {
		return "", fmt.Errorf("path escapes workspace: %s", relPath)
	}
	return clean, nil
}

func applyEdit(ws, relPath, oldStr, newStr string) (string, error) {
	if len(oldStr) > maxEditSize || len(newStr) > maxEditSize {
		return "", fmt.Errorf("old_str/new_str exceeds %d byte cap", maxEditSize)
	}
	absPath, err := resolveInWorkspace(ws, relPath)
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(absPath)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", relPath, err)
	}
	content := string(raw)
	if newStr == "" && oldStr == content {
		return "", fmt.Errorf("refusing whole-file delete through edit action for %s", relPath)
	}

	// Detect dominant line ending; normalize for matching if CRLF.
	lineEnding := "\n"
	if strings.Count(content, "\r\n") > strings.Count(content, "\n")-strings.Count(content, "\r\n") {
		lineEnding = "\r\n"
		matchContent := strings.ReplaceAll(content, "\r\n", "\n")
		matchOld := strings.ReplaceAll(oldStr, "\r\n", "\n")
		matchNew := strings.ReplaceAll(newStr, "\r\n", "\n")
		count := strings.Count(matchContent, matchOld)
		if count == 0 {
			return "", fmt.Errorf("old_str not found in %s — file may have changed since discovery, or whitespace/line-endings don't match exactly", relPath)
		}
		if count > 1 {
			return "", fmt.Errorf("old_str matches %d times in %s — must be unique; add more surrounding context", count, relPath)
		}
		updated := strings.Replace(matchContent, matchOld, matchNew, 1)
		updated = strings.ReplaceAll(updated, "\n", lineEnding)
		if err := os.WriteFile(absPath, []byte(updated), 0644); err != nil {
			return "", fmt.Errorf("write %s: %w", relPath, err)
		}
		return fmt.Sprintf("edited %s (%d bytes -> %d bytes)", relPath, len(content), len(updated)), nil
	}

	count := strings.Count(content, oldStr)
	if count == 0 {
		return "", fmt.Errorf("old_str not found in %s — file may have changed since discovery, or whitespace/line-endings don't match exactly", relPath)
	}
	if count > 1 {
		return "", fmt.Errorf("old_str matches %d times in %s — must be unique; add more surrounding context", count, relPath)
	}
	updated := strings.Replace(content, oldStr, newStr, 1)
	if err := os.WriteFile(absPath, []byte(updated), 0644); err != nil {
		return "", fmt.Errorf("write %s: %w", relPath, err)
	}
	return fmt.Sprintf("edited %s (%d bytes -> %d bytes)", relPath, len(content), len(updated)), nil
}

func applyCreate(ws, relPath, content string) (string, error) {
	if len(content) > maxEditSize {
		return "", fmt.Errorf("content exceeds %d byte cap", maxEditSize)
	}
	absPath, err := resolveInWorkspace(ws, relPath)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(absPath); err == nil {
		return "", fmt.Errorf("file already exists: %s — use edit action with old_str for existing files", relPath)
	}
	dir := filepath.Dir(absPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return "", fmt.Errorf("mkdir %s: %w", dir, err)
	}
	if err := os.WriteFile(absPath, []byte(content), 0644); err != nil {
		return "", fmt.Errorf("write %s: %w", relPath, err)
	}
	return fmt.Sprintf("created %s (%d bytes)", relPath, len(content)), nil
}

const maxShellAgentIterations = 24

// runAgenticShellJob gives the planner read-only workspace access and keeps all
// mutations on the explicit shell path. This preserves shell provenance while
// allowing the orchestrator to inspect, edit, test, and recover iteratively.
func runAgenticShellJob(job transport.DispatchRequest, ws string, ctx context.Context, emit func(string, string)) (string, bool, string) {
	max := job.MaxIterations
	if max <= 0 {
		max = 6
	}
	if max > maxShellAgentIterations {
		max = maxShellAgentIterations
	}
	iterations := 0
	discoveryBudget := max / 4
	if discoveryBudget < 3 {
		discoveryBudget = 3
	}
	lastCommand := ""
	repeatedCommandCount := 0
	commandCounts := map[string]int{}
	finish := func(out string, ok bool, errText string) (string, bool, string) {
		proof := fmt.Sprintf("provenance executor=shell requested=shell mode=agentic ws=%s iterations=%d", ws, iterations)
		if out == "" {
			out = proof
		} else {
			out = proof + "\n" + out
		}
		return out, ok, errText
	}
	transcript := strings.Builder{}
	transcript.WriteString("Task intent:\n" + job.Message + "\n")
	if job.Acceptance != "" {
		transcript.WriteString("Acceptance:\n" + job.Acceptance + "\n")
	}
	var lastOutput string
	for i := 1; i <= max; i++ {
		iterations = i
		if err := ctx.Err(); err != nil {
			return finish(lastOutput, false, "agentic shell timeout")
		}
		emit("shell_planning", fmt.Sprintf("Planning shell iteration %d/%d", i, max))
		directive := fmt.Sprintf("Execution controller: discovery has a budget of %d iteration(s). After discovery, move to edit and then verify. Current iteration is %d/%d.", discoveryBudget, i, max)
		if i > discoveryBudget {
			directive += " Discovery budget is exhausted: the next command MUST inspect a target file, edit the requested behavior, or run a focused verification command; do not repeat repository discovery."
		}
		if lastCommand != "" {
			directive += " The immediately previous command was already executed; choose a different command that advances the task: " + lastCommand
		}
		plan, err := planShellCommand(ctx, ws, transcript.String()+"\n"+directive, lastOutput)
		if err != nil {
			return finish(lastOutput, false, "shell planner: "+err.Error())
		}
		plan.Action = strings.ToLower(strings.TrimSpace(plan.Action))
		if plan.Action == "complete" {
			if i == 1 {
				return finish(lastOutput, false, "shell planner completed without executing a command")
			}
			transcript.WriteString("Decision: complete — " + plan.Reason + "\n")
			return finish(lastOutput, true, "")
		}
		if plan.Action == "blocked" {
			return finish(lastOutput, false, "shell planner blocked: "+plan.Reason)
		}
		phase := plan.Phase
		if phase == "" {
			phase = "discover"
		}
		var out string
		var ok bool
		var errText string
		actionLabel := plan.Action
		switch plan.Action {
		case "run":
			if strings.TrimSpace(plan.Command) == "" {
				return finish(lastOutput, false, "shell planner returned an invalid run decision")
			}
			if err := validateShellCommand(plan.Command, ws); err != nil {
				emit("shell_blocked", fmt.Sprintf("Iteration %d blocked: %v", i, err))
				return finish(lastOutput, false, "shell planner proposed a blocked command: "+err.Error())
			}
			if strings.TrimSpace(plan.Command) == lastCommand {
				repeatedCommandCount++
			} else {
				repeatedCommandCount = 0
			}
			lastCommand = strings.TrimSpace(plan.Command)
			commandCounts[lastCommand]++
			if repeatedCommandCount >= 2 || commandCounts[lastCommand] >= 3 {
				return finish(lastOutput, false, fmt.Sprintf("shell planner repeated command without progress: %s", plan.Command))
			}
			if i > discoveryBudget && phase == "discover" && looksLikeDiscoveryCommand(plan.Command) {
				return finish(lastOutput, false, fmt.Sprintf("planner_discovery_budget_exhausted: discovery exceeded %d iterations; next step must be edit or verify", discoveryBudget))
			}
			emit("shell_command", fmt.Sprintf("Iteration %d [%s]: %s", i, phase, plan.Command))
			out, ok, errText = executeAgenticShell(ctx, job, ws, plan.Command, emit)
		case "edit":
			emit("shell_edit", fmt.Sprintf("Iteration %d [edit]: %s", i, plan.Path))
			result, err := applyEdit(ws, plan.Path, plan.OldStr, plan.NewStr)
			out, ok, errText = result, err == nil, ""
			if err != nil {
				errText = err.Error()
				out = "edit failed: " + errText
			}
		case "create":
			emit("shell_create", fmt.Sprintf("Iteration %d [create]: %s", i, plan.Path))
			result, err := applyCreate(ws, plan.Path, plan.Content)
			out, ok, errText = result, err == nil, ""
			if err != nil {
				errText = err.Error()
				out = "create failed: " + errText
			}
		default:
			return finish(lastOutput, false, "shell planner returned an invalid decision")
		}
		lastOutput = out
		plannerOutput := maybeCompressShellOutput([]byte(out))
		transcript.WriteString(fmt.Sprintf("Iteration %d phase: %s\nAction: %s\nCommand: %s\nPath: %s\nExit success: %t\nOutput:\n%s\n", i, phase, actionLabel, plan.Command, plan.Path, ok, trimPlannerOutput(string(plannerOutput))))
		// Keep raw worker output in streamCommand/log history; only planner context gets compacted.
		if errText != "" {
			transcript.WriteString("Error: " + errText + "\n")
		}
		if !ok && i == max {
			return finish(out, false, "shell agent exhausted iterations: "+errText)
		}
	}
	return finish(lastOutput, false, "shell agent exhausted iterations")
}

func looksLikeDiscoveryCommand(command string) bool {
	first := strings.ToLower(strings.TrimSpace(command))
	for _, name := range []string{"rg ", "rg\t", "find ", "fd ", "ls ", "sed ", "head ", "tail ", "awk "} {
		if strings.HasPrefix(first, name) {
			return true
		}
	}
	return first == "rg" || first == "find" || first == "fd" || first == "ls" || first == "sed" || first == "head" || first == "tail" || first == "awk"
}

func planShellCommand(ctx context.Context, ws, transcript, lastOutput string) (shellPlan, error) {
	prompt := `You are a shell task planner. Do not execute commands yourself or use tools. Choose the next single safe action for the worker. The workspace is the command working directory; do not inspect sibling projects or parent-repository paths. Keep discovery bounded: exclude .git, vendor, node_modules, build, dist, cache, and generated directories, and cap listings/searches with head or a focused path. Once a target file has been found, STOP using rg, find, fd, ls, or repository-wide searches.

For FILE EDITS, prefer the native "edit" action over sed/awk/shell — it avoids cross-platform quoting issues entirely. For NEW FILES, use "create". For discovery, tests, and verification, use "run".

Return ONLY one valid JSON object matching one of these shapes:
{"action":"run","command":"...","reason":"...","phase":"discover|edit|verify"}
{"action":"edit","path":"relative/path.ext","old_str":"exact text to find","new_str":"replacement text","reason":"..."}
{"action":"create","path":"relative/path.ext","content":"full file content","reason":"..."}
{"action":"complete","reason":"..."}
{"action":"blocked","reason":"..."}

Rules:
- edit: path must be relative to workspace. old_str must match exactly once in the file (include enough surrounding context for uniqueness). No regex, no shell escaping.
- create: path must be relative. Fails if file already exists.
- run: use only for discovery, testing, and verification — never for file edits.
- complete: only when acceptance criteria are demonstrably satisfied with evidence.
- blocked: only when no safe next step exists.
` + transcript
	if lastOutput != "" {
		prompt += "\nLatest worker output:\n" + trimPlannerOutput(lastOutput)
	}
	bin := findBin("codex")
	if bin == "" {
		return shellPlan{}, fmt.Errorf("read-only planner unavailable: codex not found")
	}
	cmd := exec.CommandContext(ctx, bin, "exec", "--sandbox", "read-only", "--skip-git-repo-check", "--ignore-user-config", "--ignore-rules", "--ephemeral", "--color", "never", prompt)
	cmd.Dir = ws
	out, err := cmd.CombinedOutput()
	if err != nil {
		// CombinedOutput keeps the real planner failure (quota, model,
		// auth) instead of a bare "exit status 1" retried forever.
		msg := strings.TrimSpace(string(out))
		if len(msg) > 400 {
			msg = msg[len(msg)-400:]
		}
		if msg == "" {
			msg = err.Error()
		}
		return shellPlan{}, fmt.Errorf("codex planner failed: %s", msg)
	}
	plan, err := parseShellPlan(string(out))
	if err == nil {
		return plan, nil
	}
	// One bounded repair call prevents malformed formatting from consuming the
	// entire execution budget while keeping the primary planner prompt small.
	repairPrompt := fmt.Sprintf("Return only one valid JSON object for this shell plan. No Markdown and no backslashes before JSON quotes. The action value MUST be exactly one of run, complete, or blocked (never the literal string run|complete|blocked). The phase value MUST be exactly one of discover, edit, or verify. For example: {\"action\":\"run\",\"command\":\"sed -n '1,120p' app/file.php\",\"reason\":\"inspect target\",\"phase\":\"discover\"}. Parse error: %s", err)
	repair := exec.CommandContext(ctx, bin, "exec", "--sandbox", "read-only", "--skip-git-repo-check", "--ignore-user-config", "--ignore-rules", "--ephemeral", "--color", "never", repairPrompt+"\nOriginal response:\n"+trimPlannerOutput(string(out)))
	repair.Dir = ws
	repaired, repairErr := repair.Output()
	if repairErr != nil {
		return shellPlan{}, fmt.Errorf("planner_json_invalid: %v", err)
	}
	plan, parseErr := parseShellPlan(string(repaired))
	if parseErr != nil {
		return shellPlan{}, fmt.Errorf("planner_json_invalid: %v", parseErr)
	}
	return plan, nil
}

func parseShellPlan(raw string) (shellPlan, error) {
	raw = strings.TrimSpace(raw)
	if strings.HasPrefix(raw, "```") {
		lines := strings.Split(raw, "\n")
		if len(lines) >= 2 {
			raw = strings.TrimSpace(strings.Join(lines[1:len(lines)-1], "\n"))
		}
	}
	object, err := firstJSONObject(raw)
	if err != nil {
		// Some models echo an escaped JSON object. Normalize only after the
		// strict parse path fails; command contents remain schema-validated.
		object, err = firstJSONObject(strings.ReplaceAll(raw, `\"`, `"`))
		if err != nil {
			return shellPlan{}, err
		}
	}
	var plan shellPlan
	if err := json.Unmarshal([]byte(object), &plan); err != nil {
		return shellPlan{}, err
	}
	plan.Action = strings.ToLower(strings.TrimSpace(plan.Action))
	plan.Phase = strings.ToLower(strings.TrimSpace(plan.Phase))
	if plan.Action != "run" && plan.Action != "complete" && plan.Action != "blocked" && plan.Action != "edit" && plan.Action != "create" {
		return shellPlan{}, fmt.Errorf("invalid planner action %q", plan.Action)
	}
	if plan.Action == "run" && strings.TrimSpace(plan.Command) == "" {
		return shellPlan{}, fmt.Errorf("run action requires command")
	}
	if plan.Action == "edit" {
		if strings.TrimSpace(plan.Path) == "" {
			return shellPlan{}, fmt.Errorf("edit action requires path")
		}
		if plan.OldStr == "" {
			return shellPlan{}, fmt.Errorf("edit action requires old_str")
		}
	}
	if plan.Action == "create" {
		if strings.TrimSpace(plan.Path) == "" {
			return shellPlan{}, fmt.Errorf("create action requires path")
		}
		if plan.Content == "" {
			return shellPlan{}, fmt.Errorf("create action requires content")
		}
	}
	if plan.Phase != "" && plan.Phase != "discover" && plan.Phase != "edit" && plan.Phase != "verify" {
		return shellPlan{}, fmt.Errorf("invalid planner phase %q", plan.Phase)
	}
	return plan, nil
}

func firstJSONObject(raw string) (string, error) {
	start, depth := -1, 0
	quoted, escaped := false, false
	for i, r := range raw {
		if quoted {
			if escaped {
				escaped = false
			} else if r == '\\' {
				escaped = true
			} else if r == '"' {
				quoted = false
			}
			continue
		}
		if r == '"' {
			quoted = true
			continue
		}
		if r == '{' {
			if depth == 0 {
				start = i
			}
			depth++
		} else if r == '}' && depth > 0 {
			depth--
			if depth == 0 {
				return raw[start : i+1], nil
			}
		}
	}
	return "", fmt.Errorf("planner did not return a complete JSON object")
}

func executeAgenticShell(ctx context.Context, job transport.DispatchRequest, ws, command string, emit func(string, string)) (string, bool, string) {
	shell, flag := "bash", "-lc"
	if runtime.GOOS == "windows" {
		shell, flag = "cmd", "/c"
	}
	rewritten := rewriteShellCmd(command)
	cmd := exec.CommandContext(ctx, shell, flag, rewritten)
	cmd.Dir = ws
	out, err := streamCommand(cmd, job.TaskID)
	if err != nil {
		return string(out), false, err.Error()
	}
	return string(out), true, ""
}

func trimPlannerOutput(raw string) string {
	if len(raw) > 4096 {
		// Keep both declarations/context at the top and payload/save logic at
		// the bottom. Keeping only the head caused the planner to repeat the
		// same sed command because it never saw the relevant lower section.
		const half = 2048
		return raw[:half] + "\n…[middle truncated]…\n" + raw[len(raw)-half:]
	}
	return raw
}

func unsafeShellCommand(command string) bool {
	lower := strings.ToLower(strings.TrimSpace(command))
	for _, needle := range []string{"rm -rf", "git reset --hard", "git clean -fd", "git push --force", "git push -f", "sudo ", "chmod -r 777", "mkfs", "dd if=", "drop database", "| sh", "| bash"} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

func validateShellCommand(command, workspace string) error {
	if unsafeShellCommand(command) {
		return fmt.Errorf("destructive command blocked")
	}
	abs, err := filepath.Abs(workspace)
	if err != nil {
		return fmt.Errorf("invalid workspace: %w", err)
	}
	for _, token := range strings.Fields(command) {
		token = strings.Trim(token, "'\"()[]{};,:")
		// Slash-delimited search/awk regexes such as /item|description|unit/
		// are expressions, not filesystem paths.
		if strings.ContainsAny(token, "|{}") {
			continue
		}
		// Slash-delimited search/awk regexes such as /[.]js$/ or /^api\// are
		// expressions, not filesystem paths. Abs check would treat them as
		// absolute paths and block them. Real paths never contain regex chars.
		if strings.HasPrefix(token, "/") && strings.ContainsAny(token, "[]$*+?^\\") {
			continue
		}
		if token == ".." || strings.HasPrefix(token, "../") || strings.Contains(token, "/../") {
			return fmt.Errorf("path traversal blocked: %s", token)
		}
		if !filepath.IsAbs(token) || strings.HasPrefix(token, abs+string(os.PathSeparator)) || token == abs {
			continue
		}
		if strings.HasPrefix(token, "/usr/") || strings.HasPrefix(token, "/bin/") || strings.HasPrefix(token, "/opt/") {
			continue
		}
		return fmt.Errorf("path outside workspace: %s", token)
	}
	return nil
}

// commandCodeBin resolves the Command Code CLI. On Windows `cmd` is the built-in
// shell, not Command Code, so it must never be probed there or the worker would
// try to drive cmd.exe as an agent.
func commandCodeBin() string {
	if runtime.GOOS == "windows" {
		return findBinAny("cmdc", "command-code")
	}
	return findBinAny("cmd", "command-code")
}

// commandCodeBinNames lists the same candidates commandCodeBin resolves, in the
// same order. detectExecutors must advertise exactly what execution will run:
// probing `cmd` on Windows always finds cmd.exe and reports the shell banner as
// if it were the agent's version.
func commandCodeBinNames() []string {
	if runtime.GOOS == "windows" {
		return []string{"cmdc", "command-code"}
	}
	return []string{"cmd", "command-code"}
}

// ompBin resolves the oh-my-pi coding agent. The binary ships under the same
// name on every platform, so no per-OS alias is needed.
func ompBin() string {
	return findBin("omp")
}

func claudeBin() string {
	return findBin("claude")
}

// npmShimEntry is a Windows npm launcher resolved past its `.cmd` shim.
type npmShimEntry struct {
	// Entry is the JavaScript module to run, e.g. .../dist/index.mjs.
	Entry string
	// Node is the node executable used to run it.
	Node string
}

// resolveNpmShim turns an npm `.cmd`/`.ps1` launcher into the node invocation it
// wraps.
//
// Every npm install on Windows drops three launchers side by side: an
// extensionless `#!/bin/sh` script, a `.ps1`, and a `.cmd` batch file. All three
// live under a space-containing path such as "C:\Program Files\nodejs", and none
// of them can be executed by the Go worker: the batch shim re-splits the path
// ("'C:\Program' is not recognized as an internal or external command"), the
// POSIX script is not a Windows executable, and quoting through `cmd /c` loses
// the quotes again as soon as an argument contains a space — which every Kanban
// prompt does. Running the underlying module through node avoids all of it.
func resolveNpmShim(bin string) (npmShimEntry, bool) {
	if runtime.GOOS != "windows" {
		return npmShimEntry{}, false
	}
	ext := strings.ToLower(filepath.Ext(bin))
	if ext != ".cmd" && ext != ".bat" && ext != "" {
		return npmShimEntry{}, false
	}
	// <prefix>/node_modules/<pkg>/dist/index.mjs, where <prefix> is the
	// directory holding the shim.
	prefix := filepath.Dir(strings.TrimSuffix(bin, filepath.Ext(bin)))
	// Prefer the node.exe that ships beside the shim. A PATH lookup can land on
	// a version manager (Volta) whose shim resolves the module differently and
	// then hands the CLI an empty query.
	node := filepath.Join(prefix, "node.exe")
	if st, err := os.Stat(node); err != nil || st.IsDir() {
		if node = findBin("node"); node == "" {
			return npmShimEntry{}, false
		}
	}
	modules := filepath.Join(prefix, "node_modules")
	entries, err := os.ReadDir(modules)
	if err != nil {
		return npmShimEntry{}, false
	}
	// npm links global packages as direct children of node_modules.
	pkgName := strings.TrimSuffix(filepath.Base(bin), filepath.Ext(bin))
	if strings.EqualFold(pkgName, "cmdc") {
		pkgName = "command-code"
	}
	var candidates []npmShimEntry
	for _, dir := range entries {
		if !dir.IsDir() {
			continue
		}
		entry := npmPackageEntry(filepath.Join(modules, dir.Name()))
		if entry == "" {
			continue
		}
		resolved := npmShimEntry{Entry: entry, Node: node}
		// Prefer the package the shim name points at.
		if strings.EqualFold(dir.Name(), pkgName) {
			return resolved, true
		}
		candidates = append(candidates, resolved)
	}
	// An unusual alias still resolves when exactly one package exposes a module.
	if len(candidates) == 1 {
		return candidates[0], true
	}
	return npmShimEntry{}, false
}

// npmPackageEntry returns the module a global npm package exposes, preferring
// the conventional dist/index.mjs.
func npmPackageEntry(pkgDir string) string {
	for _, rel := range []string{filepath.Join("dist", "index.mjs"), filepath.Join("dist", "cli.mjs"), "index.mjs"} {
		p := filepath.Join(pkgDir, rel)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

func findBinAny(names ...string) string {
	for _, name := range names {
		if p := findBin(name); p != "" {
			return p
		}
	}
	return ""
}

// commandFor builds the exec.Cmd that runs an agent binary.
//
// On Windows an npm-installed agent is only reachable through a `.cmd` shim in a
// space-containing path, which no quoting scheme survives once an argument has a
// space — and Kanban prompts always do. Such a shim is therefore resolved to the
// node invocation it wraps (see resolveNpmShim). Everything else runs directly.
func commandFor(ctx context.Context, bin string, args ...string) *exec.Cmd {
	var cmd *exec.Cmd
	if shim, ok := resolveNpmShim(bin); ok {
		nodeArgs := make([]string, 0, len(args)+1)
		nodeArgs = append(nodeArgs, shim.Entry)
		nodeArgs = append(nodeArgs, args...)
		cmd = exec.CommandContext(ctx, shim.Node, nodeArgs...)
	} else {
		cmd = exec.CommandContext(ctx, bin, args...)
	}
	// Ensure background child processes holding inherited stdout/stderr pipes
	// cannot block cmd.Wait() indefinitely after the context expires or the main
	// agent process exits.
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

func detectExecutors() ([]string, map[string]string) {
	// `strict` marks a probe whose launcher can exit 0 while printing a
	// diagnosis instead of a release: the Windows Command Code shim answers
	// an old Node with an upgrade walkthrough, and "it printed something"
	// must not read as connected in the Overview.
	checks := []struct {
		name   string
		bins   []string
		strict bool
		node   bool
	}{
		{name: "hermes", bins: []string{"hermes"}},
		{name: "codex", bins: []string{"codex"}},
		{name: "dsh", bins: []string{"dsh"}, node: true},
		{name: "commandcode", bins: commandCodeBinNames(), strict: true, node: true},
		{name: "agy", bins: []string{"agy"}},
		{name: "omp", bins: []string{"omp"}},
		{name: "claude", bins: []string{"claude"}},
	}
	var out []string
	versions := map[string]string{}
	for _, c := range checks {
		if bin := findBinAny(c.bins...); bin != "" {
			out = append(out, c.name)
			ctx, cancel := context.WithTimeout(context.Background(), probeTimeout(c.node))
			cmd := commandFor(ctx, bin, "--version")
			if c.name == "dsh" {
				cmd.Env = dshCommandEnv()
			}
			if c.name == "commandcode" {
				// Same node-on-PATH requirement as the run itself.
				cmd.Env = nodeLauncherEnv()
			}
			b, err := cmd.CombinedOutput()
			cancel()
			versions[c.name] = probeVersion(b, err, c.strict)
		}
	}
	for _, probe := range toolProbes {
		bin := findBinAny(probe.bins...)
		if bin == "" {
			continue
		}
		versions[probe.name] = runToolProbe(bin, probe)
	}
	if v := versions["dsh"]; v != "" && !strings.HasPrefix(v, "probe failed") {
		versions["deepseek"] = v
	}
	versions["node-agent"] = "0.3.0"
	out = append(out, "shell", "exec")
	return out, versions
}

// toolProbe is one entry of the Overview's integration catalog: the tools
// that are not dispatchable executors but whose presence and release the
// fleet card reports per worker device.
type toolProbe struct {
	name string
	bins []string
	args []string
	// node marks a tool installed as a Node CLI: its shebang resolves `node`
	// through PATH, which launchd does not carry, so the probe runs with the
	// same PATH prepend the dispatch path uses.
	node   bool
	strict bool
}

// probes run in catalog order; a tool missing from this list reports as
// "not installed" on every worker forever, which is how git and codegraph
// stayed red while installed on both machines.
var toolProbes = []toolProbe{
	{name: "codegraph", bins: []string{"codegraph"}, args: []string{"--version"}},
	{name: "pen-dev", bins: []string{"pen"}, args: []string{"--version"}, node: true},
	{name: "e2e", bins: []string{"playwright"}, args: []string{"--version"}, node: true},
	{name: "git", bins: []string{"git"}, args: []string{"--version"}},
	// tailscale is the fleet's fabric rather than a dispatchable tool, so it
	// probes the daemon's status JSON: one response carries both the release
	// and the tailnet state the Overview reads as connection health, and a
	// daemon that is down fails the probe outright.
	{name: "tailscale", bins: []string{"tailscale"}, args: []string{"status", "--json"}},
}

// runToolProbe executes one catalog probe and normalizes its output.
func runToolProbe(bin string, probe toolProbe) string {
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout(probe.node))
	defer cancel()
	cmd := commandFor(ctx, bin, probe.args...)
	if probe.node {
		cmd.Env = nodeLauncherEnv()
	}
	b, err := cmd.CombinedOutput()
	if probe.name == "tailscale" {
		if err == nil {
			if v := tailscaleVersion(b); !strings.HasPrefix(v, "probe failed") {
				return v
			}
		}
		// macOS ships Tailscale as a GUI app whose bundled CLI only answers
		// inside a logged-in GUI session: from a launchd agent it fails with
		// "The Tailscale GUI failed to start", and the status probe has no
		// daemon to ask. The bundle still carries the release, and the app
		// process being alive is what the daemon being up looks like from
		// outside, so report that rather than a red dot for a working tailnet.
		if runtime.GOOS == "darwin" {
			return tailscaleDarwinFallback(darwinTailscaleRelease(bin), darwinTailscaleRunning())
		}
		return "probe failed"
	}
	version := probeVersion(b, err, probe.strict)
	// A Node CLI answers `--version` only by luck: pen.dev rejects the flag
	// ("--out or --export is required") after printing its update banner, so
	// the installed package is where its release is actually written down.
	if probe.node && strings.HasPrefix(version, "probe failed") {
		if release := npmGlobalRelease(bin); release != "" {
			return release
		}
	}
	return version
}

// probeTimeout gives a Node CLI a longer leash than a native binary: it pays
// interpreter startup plus its own update check before it answers, and a 2s
// cap turned a working install into "probe failed" on the first cold run.
func probeTimeout(node bool) time.Duration {
	if node {
		return 8 * time.Second
	}
	return 2 * time.Second
}

// npmGlobalRelease reads the release of a globally installed npm CLI from the
// package.json its bin symlink resolves into, walking up from the entry point.
// It returns "" when the bin is not a symlink into a package.
func npmGlobalRelease(bin string) string {
	target, err := filepath.EvalSymlinks(bin)
	if err != nil {
		return ""
	}
	// Entry points live a couple of levels inside the package (dist/index.mjs),
	// so walk up a bounded number of parents and stop at the first manifest.
	dir := filepath.Dir(target)
	for i := 0; i < 4; i++ {
		raw, err := os.ReadFile(filepath.Join(dir, "package.json"))
		if err == nil {
			var meta struct {
				Version string `json:"version"`
			}
			if json.Unmarshal(raw, &meta) != nil {
				return ""
			}
			return strings.TrimSpace(meta.Version)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return ""
}

// tailscaleDarwinFallback renders the two answers available on macOS without
// the daemon in the same "<release> (<state>)" shape the status probe emits.
func tailscaleDarwinFallback(release string, running bool) string {
	release = strings.TrimSpace(release)
	if release == "" {
		return "probe failed"
	}
	if running {
		return release + " (Running)"
	}
	return release + " (Stopped)"
}

// darwinTailscaleRelease reads the release out of the app bundle the CLI
// belongs to, because the bundled CLI cannot answer a version query there.
func darwinTailscaleRelease(bin string) string {
	idx := strings.Index(bin, ".app/")
	if idx < 0 {
		return ""
	}
	plist := filepath.Join(bin[:idx+len(".app")], "Contents", "Info.plist")
	out, err := exec.Command("defaults", "read", plist, "CFBundleShortVersionString").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// darwinTailscaleRunning reports whether the Tailscale app process is up.
func darwinTailscaleRunning() bool {
	return exec.Command("pgrep", "-f", "Tailscale.app/Contents/MacOS/Tailscale").Run() == nil
}

// versionHead matches a first line that LEADS with a release, optionally
// behind a tool name. It is what strict probes require: a line of prose that
// merely mentions a version ("... you're on v14.15.1.") does not lead with
// one, so it is a diagnosis rather than a release.
var versionHead = regexp.MustCompile(`^(?:\S+\s+)?v?\d+\.\d+`)

// probeVersion normalizes a `--version` probe into the one line the Overview
// shows per integration.
//
// A probe that failed, printed nothing, or answered with prose instead of a
// release must never read as connected: the "probe failed" prefix turns the
// Overview dot red and whatever follows it is the reason shown in the tooltip.
// Everything after the first line is dropped — the card has room for a word
// and a number, not a changelog.
func probeVersion(out []byte, err error, strict bool) string {
	text := strings.TrimSpace(string(out))
	if err != nil || text == "" {
		return "probe failed"
	}
	line := text
	if i := strings.IndexByte(text, '\n'); i >= 0 {
		line = strings.TrimSpace(text[:i])
	}
	if strict && !versionHead.MatchString(line) {
		return "probe failed: " + line
	}
	return line
}

// tailscaleVersion renders the status JSON for the Integration
// health view: the release plus the tailnet state, so a node
// whose daemon is up but off the tailnet reads as unhealthy.
func tailscaleVersion(jsonBody []byte) string {
	var ts struct {
		Version      string `json:"Version"`
		BackendState string `json:"BackendState"`
	}
	if json.Unmarshal(jsonBody, &ts) != nil || ts.Version == "" {
		return "probe failed"
	}
	release, _, _ := strings.Cut(ts.Version, "-")
	state := ts.BackendState
	if state == "" {
		state = "unknown"
	}
	return release + " (" + state + ")"
}

// ensureCodegraph makes sure the workspace has a codegraph index. Non-fatal:
// any failure just means the agent works without graph context.
// - .codegraph/ exists  -> skip (codegraph auto-syncs from here)
// - binary exists       -> codegraph init (60s cap)
// - no binary           -> skip (no auto-install; install manually once)
func ensureCodegraph(ws string) string {
	if _, err := os.Stat(filepath.Join(ws, ".codegraph")); err == nil {
		return "codegraph: index exists (auto-sync active)"
	}
	bin := findBin("codegraph")
	if bin == "" {
		return "codegraph: not installed, skipped (fallback: FILE_INDEX/AGENTS.md)"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "init")
	cmd.Dir = ws
	_, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		return "codegraph init: timed out after 60s (continuing without)"
	}
	if err != nil {
		return fmt.Sprintf("codegraph init failed (continuing): %v", err)
	}
	return "codegraph init: ok"
}

func projectContextPrompt(message, prequest, codegraphStatus string, continuation bool) string {
	if continuation {
		return message
	}
	if prequest == "" && codegraphStatus == "" {
		return message
	}
	return prequest + "\n\n[" + codegraphStatus + "]\n\nTask:\n" + message
}

// readPrequest returns the project prerequisites text: the server-injected
// Note from workspaces.json wins, else AGENTS.md head, else README.md head.
func readPrequest(ws, note string) string {
	if note != "" {
		return "Project prerequisites (workspaces note):\n" + note
	}
	for _, name := range []string{"AGENTS.md", "README.md"} {
		b, err := os.ReadFile(filepath.Join(ws, name))
		if err != nil {
			continue
		}
		lines := strings.Split(string(b), "\n")
		if len(lines) > 100 {
			lines = lines[:100]
		}
		return fmt.Sprintf("Project prerequisites (%s head):\n%s", name, strings.Join(lines, "\n"))
	}
	return ""
}

// rewriteShellCmd tries rtk rewrite via `rtk hook check` then `rtk rewrite`.
// Single source of truth for hermes/Claude hooks. If rtk knows a compact
// form, return rewritten; otherwise raw. 800ms cap so broken rtk never stalls.
// ponytail: `rtk rewrite` exit code is unstable across versions (observed 3
// with valid output); rely on non-empty output not starting with "No rewrite".
func maybeCompressShellOutput(raw []byte) []byte {
	if len(raw) <= 8192 {
		return raw
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "rtk", "pipe", "--ultra-compact")
	cmd.Stdin = bytes.NewReader(raw)
	compressed, err := cmd.Output()
	if err != nil || ctx.Err() != nil || len(compressed) == 0 || len(compressed) >= len(raw) {
		return raw
	}
	return compressed
}

func rewriteShellCmd(raw string) string {
	if os.Getenv("NODE_AGENT_NO_RTK") == "1" {
		return raw
	}
	// RTK's generic rewrite can turn discovery commands such as `rg --files`
	// into incompatible `grep` invocations on macOS. Preserve their semantics;
	// their output is bounded separately before it reaches planner context.
	trimmed := strings.TrimSpace(raw)
	for _, prefix := range []string{"rg", "fd", "find"} {
		if trimmed == prefix || strings.HasPrefix(trimmed, prefix+" ") {
			return raw
		}
	}
	bin := findBin("rtk")
	if bin == "" {
		if p, err := exec.LookPath("rtk"); err == nil {
			bin = p
		} else {
			return raw
		}
	}
	try := func(args ...string) (string, bool) {
		ctx, cancel := context.WithTimeout(context.Background(), 800*time.Millisecond)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, args...)
		out, _ := cmd.CombinedOutput()
		s := strings.TrimSpace(string(out))
		// An uninitialised rtk prints a banner to stdout before its
		// "No rewrite for:" line. The old prefix-only check accepted that
		// banner as the rewritten command, so bash tried to execute
		// "[rtk]" and the real command never ran. Any banner marker means
		// "no rewrite", regardless of where it appears.
		if s == "" || strings.Contains(s, "No rewrite for:") || strings.Contains(s, "[rtk]") {
			return "", false
		}
		return s, true
	}
	if s, ok := try("hook", "check", raw); ok {
		return s
	}
	if s, ok := try("rewrite", raw); ok {
		return s
	}
	return raw
}

func validateDSHBinary(bin string) error {
	// The DSH web profile is the runtime the job actually drives. If it is
	// already listening, a slow --version probe (some versions boot the plugin
	// tree even for --version) is not a reason to block the card before the
	// real bounded invocation can decide.
	if dshWebAvailable() {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "--version")
	// launchd starts the worker with a minimal PATH. dsh is a Node launcher,
	// so its health check must use the same Homebrew PATH as the real run.
	cmd.Env = dshCommandEnv()
	out, err := cmd.CombinedOutput()
	if ctx.Err() == context.DeadlineExceeded {
		if dshWebAvailable() {
			return nil
		}
		return fmt.Errorf("binary health check timed out (DSH Web/Harness may be unavailable)")
	}
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("binary health check failed: %s", msg)
	}
	return nil
}

func dshWebAvailable() bool {
	url := strings.TrimSpace(os.Getenv("NODE_AGENT_DSH_WEB_URL"))
	if url == "" {
		url = "http://127.0.0.1:3080/"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1200*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := (&http.Client{Timeout: 1500 * time.Millisecond}).Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 500
}

// nodeLauncherEnv widens PATH for node-backed launchers. On macOS the
// Command Code `cmd` is a Homebrew symlink to an .mjs file with a `#!/usr/bin/env
// node` shebang, and launchd starts the worker with a minimal PATH, so the
// version probe and every run failed with "env: node: No such file or directory".
// Mirrors the DSH fix, which prepends the same prefixes.
func nodeLauncherEnv() []string {
	return append(os.Environ(), "PATH=/opt/homebrew/bin:/usr/local/bin:"+os.Getenv("PATH"))
}

func dshCommandEnv() []string {
	env := append(os.Environ(), "PATH=/opt/homebrew/bin:/usr/local/bin:"+os.Getenv("PATH"))
	if home := dshIsolatedHome(); home != "" {
		env = append(env, "DSH_HOME="+home)
	}
	return env
}

// dshEnvWithPermission appends the user-selected DSH_PERMISSION_MODE to a dsh
// environment when set. Kept separate from dshCommandEnv so the mapping is
// unit-testable without spawning dsh.
func dshEnvWithPermission(env []string, mode string) []string {
	if mode = strings.TrimSpace(mode); mode != "" {
		env = append(env, "DSH_PERMISSION_MODE="+mode)
	}
	return env
}

// dshEnvWithModelAndEffort maps the dispatched provider, model, and effort into
// DSH_PROVIDER, DSH_MODEL, and DSH_REASONING_EFFORT environment variables read
// by the headless profile's agent-default-model patch.
// isKnownDSHProvider reports whether name is a provider the local dsh install
// can actually resolve. adit-router is the provider the shipped web profile
// declares; adit-9router is what the headless router profile declares. Cards
// carry "<provider>/<model>", so an unlisted provider here would silently
// rewrite the operator's choice to adit-9router and run the wrong model.
func isKnownDSHProvider(name string) bool {
	switch name {
	case "deepseek", "deepseek-account", "deepseek-official", "adit-9router", "adit-router",
		"gemini", "our-free-model", "opencode", "openrouter":
		return true
	}
	return false
}

func dshEnvWithModelAndEffort(env []string, provider, model, effort string) []string {
	provider = strings.TrimSpace(provider)
	// Control-plane passes the task assignee profile name (e.g. "default") in
	// Provider unless an explicit DSH provider ("deepseek-account", "deepseek", or "adit-9router")
	// was selected. Normalize non-DSH profile names so DSH uses a valid adapter.
	if !isKnownDSHProvider(provider) {
		provider = ""
	}
	model = strings.TrimSpace(model)
	effort = strings.ToLower(strings.TrimSpace(effort))
	if strings.HasPrefix(model, "deepseek-account:") {
		provider = "deepseek-account"
		model = strings.TrimPrefix(model, "deepseek-account:")
	} else if strings.HasPrefix(model, "deepseek-account/") {
		provider = "deepseek-account"
		model = strings.TrimPrefix(model, "deepseek-account/")
	} else if strings.HasPrefix(model, "deepseek:") {
		provider = "deepseek"
		model = strings.TrimPrefix(model, "deepseek:")
	} else if strings.HasPrefix(model, "deepseek/") {
		provider = "deepseek"
		model = strings.TrimPrefix(model, "deepseek/")
	} else if strings.HasPrefix(model, "adit-9router:") {
		provider = "adit-9router"
		model = strings.TrimPrefix(model, "adit-9router:")
	} else if strings.HasPrefix(model, "adit-9router/") {
		provider = "adit-9router"
		model = strings.TrimPrefix(model, "adit-9router/")
	} else if strings.HasPrefix(model, "adit-router:") {
		provider = "adit-router"
		model = strings.TrimPrefix(model, "adit-router:")
	} else if strings.HasPrefix(model, "adit-router/") {
		provider = "adit-router"
		model = strings.TrimPrefix(model, "adit-router/")
	}
	lowerModel := strings.ToLower(model)
	if lowerModel == "deepseek-v4.1-flash" || lowerModel == "deepseek/deepseek-v4.1-flash" || lowerModel == "deepseek-v4-flash" {
		if provider == "" || provider == "deepseek-account" {
			model = "deepseek-flash"
			provider = "deepseek-account"
		}
	} else if lowerModel == "deepseek-flash" || lowerModel == "deepseek-v4-pro" {
		if provider == "" {
			provider = "deepseek-account"
		}
	} else if model != "" && provider == "" {
		provider = "adit-9router"
	}
	// The picker reads the running host's live catalog, where the router provider
	// is named adit-router (the web profile's name for it). A card runs the
	// headless profile, which declares the same router as adit-9router, so the
	// provider is translated rather than the operator's choice thrown away.
	if provider == "adit-router" {
		provider = "adit-9router"
	}
	if provider != "" {
		env = append(env, "DSH_PROVIDER="+provider)
	}
	if model != "" {
		env = append(env, "DSH_MODEL="+model)
	}
	switch effort {
	case "off", "low", "high", "max":
		env = append(env, "DSH_REASONING_EFFORT="+effort)
	case "medium":
		env = append(env, "DSH_REASONING_EFFORT=high")
	}
	return env
}

// dshIsolatedHome returns the private DSH_HOME agent-dispatched headless runs
// must use, creating it on first use. A user-owned `dsh web` daemon holds a
// kernel flock lease on every session it has open, for the whole life of its
// write handle, with no expiry by design (see dsh-session-persistence-jsonl
// lease.js). Sharing ~/.dsh therefore makes every agent continuation of a
// session the user has opened fail with "already owned by an active write
// handle" — retrying cannot win, because the holder is a long-lived daemon.
// The isolated home keeps sessions, storages and locks private; the user's
// config files are symlinked in so credentials and profiles stay in sync.
func dshIsolatedHome() string {
	if override := strings.TrimSpace(os.Getenv("NODE_AGENT_DSH_HOME")); override != "" {
		return override
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	iso := filepath.Join(home, ".dsh-nodeagent")
	if err := os.MkdirAll(iso, 0o700); err != nil {
		log.Printf("dsh isolated home: mkdir %s: %v (falling back to shared ~/.dsh)", iso, err)
		return ""
	}
	shared := filepath.Join(home, ".dsh")
	for _, name := range []string{"profiles", "settings.yaml", ".credentials.yaml", ".anonymous-user-id", "llm-deepseek"} {
		src := filepath.Join(shared, name)
		if _, err := os.Stat(src); err != nil {
			continue
		}
		dst := filepath.Join(iso, name)
		if fi, err := os.Lstat(dst); err == nil {
			if fi.Mode()&os.ModeSymlink != 0 {
				if target, readErr := os.Readlink(dst); readErr == nil && target == src {
					continue
				}
			}
			_ = os.RemoveAll(dst)
		}
		_ = os.Symlink(src, dst)
	}
	return iso
}

func findBin(name string) string {
	if b, err := exec.LookPath(name); err == nil {
		return b
	}
	for _, p := range binCandidates(runtime.GOOS, os.Getenv, name) {
		if p == "" {
			continue
		}
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	// Versioned package-manager prefixes. A node installed through nvm puts its
	// binaries under ~/.nvm/versions/node/<version>/bin, which no fixed candidate
	// list can name; npm -g on Windows lands in %APPDATA%\npm. Measured need: the
	// Command Code CLI resolved in a terminal but not under launchd, so the node
	// advertised "cmd not found" while the same node could run it.
	patterns := []string{
		filepath.Join(os.Getenv("HOME"), ".nvm", "versions", "node", "*", "bin", name),
		filepath.Join(os.Getenv("USERPROFILE"), "AppData", "Roaming", "npm", name+".cmd"),
	}
	for _, pattern := range patterns {
		matches, err := filepath.Glob(pattern)
		if err != nil || len(matches) == 0 {
			continue
		}
		// Any installed version of the tool will do — the catalog is the same for
		// all of them — so the first existing match wins. Picking "newest" would
		// need real version comparison for no benefit.
		sort.Strings(matches)
		for _, match := range matches {
			if st, err := os.Stat(match); err == nil && !st.IsDir() {
				return match
			}
		}
	}
	return ""
}

// binCandidates lists the absolute paths a tool can live at on a platform.
//
// findBin walks these before LookPath because the agent runs under launchd
// (macOS) and a scheduled task (Windows), whose PATH is minimal: Homebrew,
// ~/.local/bin, the Tailscale app bundle on macOS and the per-user tool
// installs on Windows are all invisible to that PATH — which is why
// tailscale, codegraph and git read as "not installed" while installed.
//
// goos and getenv are parameters so the platform rules stay testable from
// a host of any other platform.
func binCandidates(goos string, getenv func(string) string, name string) []string {
	home := getenv("HOME")
	if home == "" {
		home = getenv("USERPROFILE")
	}
	var paths []string
	if home != "" {
		paths = append(paths, filepath.Join(home, ".local", "bin", name))
	}
	paths = append(paths, "/opt/homebrew/bin/"+name, "/usr/local/bin/"+name)

	if goos == "windows" {
		local := getenv("LOCALAPPDATA")
		paths = append(paths,
			// Per-user tool installs, e.g. %LOCALAPPDATA%\codegraph\current\bin.
			filepath.Join(local, name, "current", "bin", name+".cmd"),
			filepath.Join(local, "Programs", name, name+".exe"),
			filepath.Join(local, name+".exe"),
			filepath.Join(getenv("APPDATA"), "npm", name+".cmd"),
			filepath.Join(getenv("ProgramFiles"), name, name+".exe"),
		)
	}

	// Tailscale is the one catalog tool that ships as an app bundle (macOS)
	// and under a capitalised Program Files directory (Windows), so neither
	// the plain name nor the plain directory finds it.
	if name == "tailscale" {
		switch goos {
		case "darwin":
			paths = append(paths, "/Applications/Tailscale.app/Contents/MacOS/Tailscale")
		case "windows":
			paths = append(paths, filepath.Join(getenv("ProgramFiles"), "Tailscale", "tailscale.exe"))
		}
	}
	return paths
}

func runSpawnSpecJob(ctx context.Context, job transport.DispatchRequest, ws string, deadline time.Duration, emit func(string, string), chunkSink func(string)) (string, bool, string) {
	if job.Spawn == nil || len(job.Spawn.Argv) == 0 {
		return "", false, "exec requires spawn.argv"
	}
	binName := strings.TrimSpace(job.Spawn.Argv[0])
	if binName == "" {
		return "", false, "exec requires non-empty spawn.argv[0]"
	}
	bin := binName
	if !filepath.IsAbs(bin) {
		switch strings.ToLower(binName) {
		case "commandcode", "cmd", "cmdc", "command-code":
			if resolved := commandCodeBin(); resolved != "" {
				bin = resolved
			} else {
				return "", false, "executor_unavailable: " + binName
			}
		default:
			if resolved := findBin(binName); resolved != "" {
				bin = resolved
			} else {
				return "", false, "executor_unavailable: " + binName
			}
		}
	}

	sctx := ctx
	var scancel context.CancelFunc
	if job.Spawn.TimeoutS > 0 {
		d := time.Duration(job.Spawn.TimeoutS) * time.Second
		if d < minJobTimeout {
			d = minJobTimeout
		}
		if d > maxJobTimeout {
			d = maxJobTimeout
		}
		sctx, scancel = context.WithTimeout(context.Background(), d)
		defer scancel()
		deadline = d
	}

	cmd := commandFor(sctx, bin, job.Spawn.Argv[1:]...)
	cwd := strings.TrimSpace(job.Spawn.Cwd)
	if cwd == "" {
		cwd = ws
	}
	cmd.Dir = cwd
	baseEnv := nodeLauncherEnv()
	if strings.EqualFold(binName, "dsh") {
		baseEnv = dshCommandEnv()
	}
	cmd.Env = mergeProcessEnv(baseEnv, job.Spawn.Env)
	if job.Spawn.Stdin != "" {
		cmd.Stdin = strings.NewReader(job.Spawn.Stdin)
	}

	emit("executor_resolved", "Resolved generic spawn: "+binName)
	emit("process_spawned", "Starting agent process")
	out, err := streamCommandWithSink(cmd, job.TaskID, chunkSink)
	emit("process_exited", "Agent process finished")

	if sctx.Err() == context.DeadlineExceeded {
		return string(out), false, fmt.Sprintf("node_agent_job_timeout: job timed out after %s", deadline)
	}
	if err != nil {
		return string(out), false, err.Error()
	}
	return string(out), true, ""
}

func streamCommand(cmd *exec.Cmd, taskID string) ([]byte, error) {
	return streamCommandWithSink(cmd, taskID, nil)
}

func streamCommandWithSink(cmd *exec.Cmd, taskID string, chunkSink func(string)) ([]byte, error) {
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	stdoutCh := make(chan []byte, 64)
	stderrCh := make(chan []byte, 64)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := stdout.Read(buf)
			if n > 0 {
				b := make([]byte, n)
				copy(b, buf[:n])
				stdoutCh <- b
			}
			if err != nil {
				close(stdoutCh)
				return
			}
		}
	}()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := stderr.Read(buf)
			if n > 0 {
				b := make([]byte, n)
				copy(b, buf[:n])
				stderrCh <- b
			}
			if err != nil {
				close(stderrCh)
				return
			}
		}
	}()
	var out []byte
	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()
	var pending []byte
	// flushSync posts the pending chunk and waits. The final flush must be
	// synchronous: streamCommand's caller uploads the captured output as the
	// job result, so returning before the last chunk is persisted would race
	// the result post against it.
	flushSync := func() {
		if len(pending) == 0 {
			return
		}
		if chunkSink != nil {
			chunkSink(string(pending))
		} else {
			_ = postJSON(nodeAgentBase()+"/api/nodes/progress", transport.ProgressRequest{TaskID: taskID, Chunk: string(pending)})
		}
		pending = nil
	}
	// flushAsync posts the pending chunk in the background and starts a fresh
	// batch. Ticker-driven flushes are progress telemetry and must not sit on
	// the critical path: each post is a full round trip to the control plane
	// (~65ms over a DERP relay), and blocking on it stalls reading stdout.
	// Callers that need durability use flushSync.
	//
	// In-flight posts are tracked so the trailing flushSync cannot overtake
	// them — the control plane replays chunks in arrival order, so an
	// out-of-order tail would scramble the streamed log.
	var inFlight sync.WaitGroup
	flushAsync := func() {
		if len(pending) == 0 {
			return
		}
		chunk := pending
		pending = nil
		inFlight.Add(1)
		go func() {
			defer inFlight.Done()
			if chunkSink != nil {
				chunkSink(string(chunk))
			} else {
				_ = postJSON(nodeAgentBase()+"/api/nodes/progress", transport.ProgressRequest{TaskID: taskID, Chunk: string(chunk)})
			}
		}()
	}
	// Exit as soon as both streams are closed. The previous condition also
	// waited on `pending != nil`, which only the 400ms ticker could clear, so
	// every job stalled a full tick after its process had already exited.
	// The trailing flushSync delivers the last chunk immediately instead.
	stdoutOpen, stderrOpen := true, true
	for stdoutOpen || stderrOpen {
		select {
		case chunk, ok := <-stdoutCh:
			if !ok {
				stdoutOpen = false
				continue
			}
			out = append(out, chunk...)
			pending = append(pending, chunk...)
		case chunk, ok := <-stderrCh:
			if !ok {
				stderrOpen = false
				continue
			}
			out = append(out, chunk...)
			pending = append(pending, chunk...)
		case <-ticker.C:
			flushAsync()
		}
	}
	// Drain background posts before the final chunk so the stream stays ordered,
	// then deliver the tail synchronously.
	inFlight.Wait()
	flushSync()
	waitErr := cmd.Wait()
	return out, waitErr
}

// dshHome is the DSH_HOME the worker runs against: the isolated home when
// available, else the user's real ~/.dsh. Anything reading or writing DSH
// on-disk state must resolve through this so it stays in the same home the
// headless process was launched with.
func dshHome() string {
	if iso := dshIsolatedHome(); iso != "" {
		return iso
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".dsh")
}

// dshWorkspaceRegistryPath is the DSH workspace registry file inside dshHome.
func dshWorkspaceRegistryPath() string {
	home := dshHome()
	if home == "" {
		return ""
	}
	return filepath.Join(home, "storages", "workspace.json")
}

// dirNewestModTime returns the newest modification time among the direct
// entries of dir. Comparing files — not the directory — is required because
// rewriting a transcript in place leaves the parent directory's mtime
// unchanged, which would make a published session look permanently current.
func dirNewestModTime(dir string) (time.Time, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return time.Time{}, err
	}
	newest := time.Time{}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if info.ModTime().After(newest) {
			newest = info.ModTime()
		}
	}
	if newest.IsZero() {
		return time.Time{}, fmt.Errorf("no readable entries in %s", dir)
	}
	return newest, nil
}

// publishSessionToLegacyHome mirrors a finished agent session back into the
// user's ~/.dsh so the `dsh web` UI can list and open it. Agents run under an
// isolated DSH_HOME, which keeps their lock off the daemon's session lock; the
// UI reads only ~/.dsh, so without this mirror agent work is invisible there.
// Only the transcript is copied — never session.lock, or the two homes would
// share the inode that caused the original conflict.
func publishSessionToLegacyHome(sessionID, workspacePath string) bool {
	iso := dshIsolatedHome()
	sessionID = strings.TrimSpace(sessionID)
	if iso == "" || sessionID == "" {
		return false
	}
	canonical, err := filepath.EvalSymlinks(workspacePath)
	if err != nil {
		return false
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	dirName := dshSessionDirName(canonical)
	src := filepath.Join(iso, "sessions", dirName, sessionID)
	dst := filepath.Join(home, ".dsh", "sessions", dirName, sessionID)
	srcInfo, err := dirNewestModTime(src)
	if err != nil {
		return false
	}
	if dstTime, err := dirNewestModTime(dst); err == nil && !srcInfo.After(dstTime) {
		// Already mirrored and not newer. Refreshing is skipped so a session the
		// web UI advanced is never rolled back.
		return false
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		log.Printf("dsh session publish %s: mkdir: %v", sessionID, err)
		return false
	}
	if err := copyDirTree(src, dst); err != nil {
		log.Printf("dsh session publish %s: %v (web UI may not list this session)", sessionID, err)
		return false
	}
	// The copied lock file is meaningless (and misleading) in the target home.
	_ = os.Remove(filepath.Join(dst, "session.lock"))
	// The UI enumerates sessions from the registry, so listing the transcript is
	// not enough: register it there too, or the session stays invisible.
	if err := registerDSHWorkspaceInRegistry(
		filepath.Join(home, ".dsh", "storages", "workspace.json"), canonical, sessionID,
	); err != nil {
		log.Printf("dsh session publish %s: registry: %v (web UI may not list this session)", sessionID, err)
		return false
	}
	log.Printf("dsh session publish: mirrored session %s to %s", sessionID, dst)
	return true
}

// dshSessionDirName mirrors DSH's on-disk session directory naming: the
// canonical cwd with separators flattened, fenced by "--". e.g.
// /Users/x/Development/blog -> --Users-x-Development-blog--
func dshSessionDirName(cwd string) string {
	return "-" + strings.ReplaceAll(cwd, string(filepath.Separator), "-") + "--"
}

// adoptLegacyDSHSession copies a session created before the isolated home
// existed (living under the user's ~/.dsh) into the worker's private home, so
// continuations of already-bound cards keep working. Returns true when a copy
// was made. The copy is the point: it gets its own lock inode, so the user's
// live `dsh web` daemon keeps its lease on the original without blocking the
// worker. Existing sessions are never overwritten.
func adoptLegacyDSHSession(sessionID, workspacePath string) bool {
	iso := dshIsolatedHome()
	sessionID = strings.TrimSpace(sessionID)
	if iso == "" || sessionID == "" {
		return false
	}
	canonical, err := filepath.EvalSymlinks(workspacePath)
	if err != nil {
		return false
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	dirName := dshSessionDirName(canonical)
	src := filepath.Join(home, ".dsh", "sessions", dirName, sessionID)
	dst := filepath.Join(iso, "sessions", dirName, sessionID)
	if _, err := os.Stat(src); err != nil {
		return false
	}
	if _, err := os.Lstat(dst); err == nil {
		return false // already adopted
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		log.Printf("dsh session adopt %s: mkdir: %v", sessionID, err)
		return false
	}
	if err := copyDirTree(src, dst); err != nil {
		_ = os.RemoveAll(dst)
		log.Printf("dsh session adopt %s: %v (falling back to legacy session store)", sessionID, err)
		return false
	}
	log.Printf("dsh session adopt: copied legacy session %s for workspace %s", sessionID, canonical)
	return true
}

// copyDirTree recursively copies files and directories, preserving modes and
// never following symlinks (a symlinked lock file would defeat the isolation).
func copyDirTree(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	info, err := os.Stat(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dst, info.Mode().Perm()); err != nil {
		return err
	}
	for _, entry := range entries {
		from := filepath.Join(src, entry.Name())
		to := filepath.Join(dst, entry.Name())
		entryInfo, err := os.Lstat(from)
		if err != nil {
			return err
		}
		if entryInfo.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if entryInfo.IsDir() {
			if err := copyDirTree(from, to); err != nil {
				return err
			}
			continue
		}
		// Regular file (the read-only lock is copied to a fresh inode).
		if entryInfo.Mode()&os.ModeType != 0 {
			continue
		}
		raw, err := os.ReadFile(from)
		if err != nil {
			return err
		}
		if err := os.WriteFile(to, raw, entryInfo.Mode().Perm()); err != nil {
			return err
		}
	}
	return nil
}

func dshWorkspaceID(workspacePath string) string {
	canonicalPath, err := filepath.EvalSymlinks(workspacePath)
	if err != nil {
		return ""
	}
	path := dshWorkspaceRegistryPath()
	if path == "" {
		return ""
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var storage dshWorkspaceStorage
	if json.Unmarshal(raw, &storage) != nil {
		return ""
	}
	for id, workspace := range storage.Tables.Workspaces {
		storedPath, pathErr := filepath.EvalSymlinks(workspace.Path)
		if pathErr == nil && storedPath == canonicalPath {
			return id
		}
	}
	return ""
}

func registerDeepSeekHarnessWorkspace(workspacePath, sessionID string) error {
	path := dshWorkspaceRegistryPath()
	if path == "" {
		return fmt.Errorf("resolve dsh home: no usable DSH_HOME")
	}
	return registerDSHWorkspaceInRegistry(path, workspacePath, sessionID)
}

// registerDSHWorkspaceInRegistry adds a session to the workspace registry at
// `path`, creating both the registry and the entry when absent. Called for the
// agent's isolated home and, on publish, for the user's ~/.dsh registry — the
// `dsh web` UI enumerates sessions from there, not from the session directory.
func registerDSHWorkspaceInRegistry(path, workspacePath, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" || strings.TrimSpace(workspacePath) == "" {
		return fmt.Errorf("dsh workspace registration requires workspace and session")
	}
	canonicalPath, err := filepath.EvalSymlinks(workspacePath)
	if err != nil {
		return fmt.Errorf("canonicalize workspace: %w", err)
	}
	if path == "" {
		return fmt.Errorf("resolve dsh home: no usable DSH_HOME")
	}
	dshWorkspaceMu.Lock()
	defer dshWorkspaceMu.Unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		// First run in a fresh isolated home: DSH has not written its workspace
		// registry yet. Start an empty one instead of failing the dispatch.
		if os.IsNotExist(err) {
			raw = []byte(`{"unit":{},"global":{},"tables":{"workspaces":{}}}`)
		} else {
			return fmt.Errorf("read workspace registry: %w", err)
		}
	}
	var storage dshWorkspaceStorage
	if err := json.Unmarshal(raw, &storage); err != nil {
		return fmt.Errorf("decode workspace registry: %w", err)
	}
	if storage.Tables.Workspaces == nil {
		storage.Tables.Workspaces = map[string]dshWorkspace{}
	}
	var workspaceID string
	for id, workspace := range storage.Tables.Workspaces {
		storedPath, pathErr := filepath.EvalSymlinks(workspace.Path)
		if pathErr == nil && storedPath == canonicalPath {
			workspaceID = id
			if !containsString(workspace.SessionIDs, sessionID) {
				workspace.SessionIDs = append([]string{sessionID}, workspace.SessionIDs...)
			}
			workspace.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
			storage.Tables.Workspaces[id] = workspace
			break
		}
	}
	if workspaceID == "" {
		workspaceID, err = newUUID()
		if err != nil {
			return err
		}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		storage.Tables.Workspaces[workspaceID] = dshWorkspace{
			Path: canonicalPath, Title: filepath.Base(canonicalPath),
			SessionIDs: []string{sessionID}, CreatedAt: now, UpdatedAt: now,
		}
		ids, _ := storage.Global["workspaceIds"].([]any)
		storage.Global["workspaceIds"] = append([]any{workspaceID}, ids...)
	}
	updated, err := json.MarshalIndent(storage, "", "  ")
	if err != nil {
		return fmt.Errorf("encode workspace registry: %w", err)
	}
	tmp := path + ".tmp"
	// The registry lives under DSH_HOME/storages, which may not exist yet in a
	// freshly created isolated home.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("prepare workspace registry dir: %w", err)
	}
	if err := os.WriteFile(tmp, append(updated, '\n'), 0644); err != nil {
		return fmt.Errorf("write workspace registry: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("commit workspace registry: %w", err)
	}
	return nil
}

func containsString(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func newUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s", hex.EncodeToString(b[0:4]), hex.EncodeToString(b[4:6]), hex.EncodeToString(b[6:8]), hex.EncodeToString(b[8:10]), hex.EncodeToString(b[10:16])), nil
}

// ensureDSHWorkspace resolves (creating when needed) the durable workspace id
// for an existing directory. DSH's own registry is the source of truth for
// grouping, so record-pre-create reuses exactly what a GUI-created workspace
// would: the same canonical path yields the same id, and a pre-created record
// with no sessions is returned unchanged. Must stay in sync with the schema
// DSH writes for its workspace records.
func ensureDSHWorkspace(workspacePath string) (string, error) {
	path := dshWorkspaceRegistryPath()
	if path == "" {
		return "", fmt.Errorf("resolve dsh home: no usable DSH_HOME")
	}
	canonicalPath, err := filepath.EvalSymlinks(workspacePath)
	if err != nil {
		return "", fmt.Errorf("canonicalize workspace: %w", err)
	}
	dshWorkspaceMu.Lock()
	defer dshWorkspaceMu.Unlock()
	raw, err := os.ReadFile(path)
	if err != nil {
		// DSH has not written its workspace registry yet. Start an empty one
		// instead of failing the dispatch.
		if os.IsNotExist(err) {
			raw = []byte(`{"unit":{},"global":{},"tables":{"workspaces":{}}}`)
		} else {
			return "", fmt.Errorf("read workspace registry: %w", err)
		}
	}
	var storage dshWorkspaceStorage
	if err := json.Unmarshal(raw, &storage); err != nil {
		return "", fmt.Errorf("decode workspace registry: %w", err)
	}
	if storage.Tables.Workspaces == nil {
		storage.Tables.Workspaces = map[string]dshWorkspace{}
	}
	for id, workspace := range storage.Tables.Workspaces {
		storedPath, pathErr := filepath.EvalSymlinks(workspace.Path)
		if pathErr == nil && storedPath == canonicalPath {
			return id, nil
		}
	}
	workspaceID, err := newUUID()
	if err != nil {
		return "", err
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if storage.Global == nil {
		storage.Global = map[string]any{}
	}
	storage.Tables.Workspaces[workspaceID] = dshWorkspace{
		Path: canonicalPath, Title: filepath.Base(canonicalPath),
		SessionIDs: []string{}, CreatedAt: now, UpdatedAt: now,
	}
	ids, _ := storage.Global["workspaceIds"].([]any)
	storage.Global["workspaceIds"] = append([]any{workspaceID}, ids...)
	updated, err := json.MarshalIndent(storage, "", "  ")
	if err != nil {
		return "", fmt.Errorf("encode workspace registry: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("prepare workspace registry dir: %w", err)
	}
	if err := os.WriteFile(tmp, append(updated, '\n'), 0644); err != nil {
		return "", fmt.Errorf("write workspace registry: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("commit workspace registry: %w", err)
	}
	return workspaceID, nil
}

func deepSeekHarnessArgs(sessionID string) []string {
	args := []string{"--profile", "headless", "--json"}
	if strings.TrimSpace(sessionID) != "" {
		args = append(args, "--session-id", strings.TrimSpace(sessionID))
	}
	return args
}

// commandCodeArgs builds the headless Command Code invocation. A first run omits
// --resume so the CLI mints a real session and returns its id; a continuation
// resumes the exact session the control plane bound to this card. The
// permission mode is user-selectable (standard|plan|accept-edits|yolo); an
// empty mode keeps the historical --yolo so existing dispatches are unchanged.
func commandCodeArgs(job transport.DispatchRequest, jsonOutput bool) []string {
	args := []string{"-p", "--skip-onboarding"}
	switch strings.TrimSpace(job.CommandCodeMode) {
	case "plan":
		args = append(args, "--plan")
	case "accept-edits":
		args = append(args, "--accept-edits")
	case "standard":
		args = append(args, "--permission-mode", "standard")
	case "yolo", "":
		args = append(args, "--yolo")
	default:
		// Unknown mode fails safe to the historical default rather than
		// emitting an unrecognized flag the CLI would reject.
		args = append(args, "--yolo")
	}
	if jsonOutput {
		args = append(args, "--output-format", "json")
	} else {
		args = append(args, "--output-format", "text")
	}
	if model := strings.TrimSpace(job.Model); model != "" && !strings.EqualFold(model, "default") && !strings.EqualFold(model, "auto") {
		args = append(args, "-m", model)
	}
	switch strings.ToLower(strings.TrimSpace(job.Effort)) {
	case "low", "medium", "high":
		args = append(args, "--effort", strings.ToLower(strings.TrimSpace(job.Effort)))
	case "max":
		args = append(args, "--effort", "high")
	}
	if sessionID := strings.TrimSpace(job.CommandCodeSessionID); sessionID != "" {
		args = append(args, "--resume", sessionID)
	}
	return args
}

// commandCodeResultEvent is the terminal NDJSON frame emitted by
// `cmd -p --output-format json`. Every field except the type is optional: a run
// that dies before a session resolves omits sessionId entirely.
type commandCodeResultEvent struct {
	Type       string `json:"type"`
	Subtype    string `json:"subtype"`
	SessionID  string `json:"sessionId"`
	FinalText  string `json:"finalText"`
	StopReason string `json:"stopReason"`
	HasUsage   bool   `json:"-"`
	Usage      *struct {
		InputTokens     int64 `json:"inputTokens"`
		OutputTokens    int64 `json:"outputTokens"`
		TotalTokens     int64 `json:"totalTokens"`
		CacheReadTokens int64 `json:"cacheReadTokens"`
	} `json:"usage"`
}

func parseCommandCodeResultEvent(raw []byte) (string, string, bool) {
	var sessionID, finalText string
	var hasUsage bool
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var event commandCodeResultEvent
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			// A partially streamed trailing line lands here; the next poll re-parses it.
			continue
		}
		if event.Type != "result" {
			continue
		}
		sessionID = strings.TrimSpace(event.SessionID)
		finalText = event.FinalText
		hasUsage = event.Usage != nil
	}
	return sessionID, finalText, hasUsage
}

// ompArgs builds the headless oh-my-pi invocation. A first run omits --resume
// so the CLI mints a real session and returns its id; a continuation resumes the
// exact session the control plane bound to this card. --mode json makes the run
// emit NDJSON so the worker can prove session identity, and --auto-approve
// removes the interactive approval prompt a headless worker cannot answer.
func ompArgs(job transport.DispatchRequest) []string {
	args := []string{"-p", "--auto-approve", "--mode", "json"}
	if sessionID := strings.TrimSpace(job.OMPSessionID); sessionID != "" {
		args = append(args, "--resume", sessionID)
	}
	return args
}

func claudeArgs(job transport.DispatchRequest) []string {
	args := []string{"-p", "--output-format", "json", "--permission-mode", "bypassPermissions"}
	if sessionID := strings.TrimSpace(job.ClaudeSessionID); sessionID != "" {
		args = append(args, "--resume", sessionID)
	}
	return args
}

type claudeResult struct {
	Type      string `json:"type"`
	Subtype   string `json:"subtype"`
	SessionID string `json:"session_id"`
	Result    string `json:"result"`
	IsError   bool   `json:"is_error"`
}

func parseClaudeResult(raw []byte) claudeResult {
	var result claudeResult
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var candidate claudeResult
		if json.Unmarshal([]byte(line), &candidate) != nil || candidate.Type != "result" {
			continue
		}
		result = candidate
	}
	return result
}

// ompSessionFrame matches the session identity that any `omp --mode json` frame
// may carry. omp spreads it across different frame types (a top-level sessionId
// on state/result frames, a nested one on open_session data), so the extractor
// probes both rather than binding to one frame schema.
type ompSessionFrame struct {
	Type      string `json:"type"`
	SessionID string `json:"sessionId"`
	Data      *struct {
		SessionID string `json:"sessionId"`
	} `json:"data"`
}

// parseOmpSessionID extracts the session id from omp's NDJSON output. It is
// deliberately tolerant: any frame carrying a session id counts, because a
// version that renames or reshapes frames must degrade to "unknown session"
// rather than fail a run that actually succeeded. Provenance and proof lines
// are not JSON and are skipped.
func parseOmpSessionID(raw []byte) string {
	sessionID := ""
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		var frame ompSessionFrame
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			// A partially streamed trailing line lands here; the next poll re-parses it.
			continue
		}
		if id := strings.TrimSpace(frame.SessionID); id != "" {
			sessionID = id
			continue
		}
		if frame.Data != nil {
			if id := strings.TrimSpace(frame.Data.SessionID); id != "" {
				sessionID = id
			}
		}
	}
	return sessionID
}

// commandCodeRejectsJSONOutput detects a CLI build that predates
// --output-format json. Only a flag complaint counts: a genuine task failure
// must never be mistaken for an unsupported flag and retried.
func commandCodeRejectsJSONOutput(out []byte) bool {
	text := strings.ToLower(string(out))
	if !strings.Contains(text, "unknown") && !strings.Contains(text, "invalid") && !strings.Contains(text, "unrecognized") {
		return false
	}
	return strings.Contains(text, "output-format") || strings.Contains(text, "--output-format")
}

// commandCodeJSONOutputRequested reports whether the run used the JSON stream.
func commandCodeJSONOutputRequested(args []string) bool {
	for i, arg := range args {
		if arg == "--output-format" && i+1 < len(args) {
			return args[i+1] == "json"
		}
		if arg == "--output-format=json" {
			return true
		}
	}
	return false
}

var (
	commandCodeJSONMu    sync.Mutex
	commandCodeJSONByBin = map[string]bool{}
)

// commandCodeJSONCached reports a previously probed binary's capability.
func commandCodeJSONCached(bin string) (bool, bool) {
	commandCodeJSONMu.Lock()
	defer commandCodeJSONMu.Unlock()
	supported, ok := commandCodeJSONByBin[bin]
	return supported, ok
}

func commandCodeRememberJSONSupport(bin string, supported bool) {
	commandCodeJSONMu.Lock()
	defer commandCodeJSONMu.Unlock()
	commandCodeJSONByBin[bin] = supported
	if !supported {
		log.Printf("commandcode: %s does not support --output-format json; falling back to text", bin)
	}
}

// commandCodeSupportsJSON records the probe result for this binary.
func commandCodeSupportsJSON(bin string, probe []byte) bool {
	supported := !commandCodeRejectsJSONOutput(probe)
	commandCodeRememberJSONSupport(bin, supported)
	return supported
}

var dshSessionEventRE = regexp.MustCompile(`\"type\"\s*:\s*\"session\"[^{\n}]*\"sessionId\"\s*:\s*\"([^\"]+)\"(?:[^{}\n]*\"cwd\"\s*:\s*\"([^\"]*)\")?`)

func parseDeepSeekHarnessSessionEvent(raw []byte) (string, string) {
	text := string(raw)
	for _, line := range strings.Split(text, "\n") {
		var event struct {
			Type      string `json:"type"`
			SessionID string `json:"sessionId"`
			CWD       string `json:"cwd"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(line)), &event) == nil && event.Type == "session" && event.SessionID != "" {
			return event.SessionID, event.CWD
		}
	}
	if match := dshSessionEventRE.FindStringSubmatch(text); len(match) > 1 {
		return match[1], match[2]
	}
	return "", ""
}

func nodeAgentBase() string {
	if v := os.Getenv("NODE_AGENT_SERVER"); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://100.64.0.1:8788"
}
