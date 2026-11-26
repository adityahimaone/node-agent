package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"node-agent/internal/heartbeat"
	"node-agent/internal/session"
	"node-agent/internal/transport"
)

type grpcSession struct {
	nodeID   string
	out      chan *transport.ServerFrame
	done     chan struct{}
	doneOnce sync.Once
}

func (s *grpcSession) closeDone() { s.doneOnce.Do(func() { close(s.done) }) }

var grpcSessions = struct {
	sync.RWMutex
	m map[string]*grpcSession
}{m: map[string]*grpcSession{}}
var deliveries = session.NewManager(660 * time.Second)

func grpcToken(ctx context.Context) bool {
	want := authTokenValue()
	if want == "" {
		return true
	}
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return false
	}
	for _, key := range []string{"x-node-agent-token", "authorization"} {
		for _, v := range md.Get(key) {
			if v == want || v == "Bearer "+want {
				return true
			}
		}
	}
	return false
}

// tokenResolver is the gRPC lane's token source, indirect so
// tests can pin it. Production resolves the same shared secret
// the HTTP lane does — ~/.hermes/node-agent.env first, then the
// environment — on every Connect, so a token provisioned or
// rotated in the file takes effect without a restart.
var tokenResolver = nodeAgentToken

func authTokenValue() string { return tokenResolver() }

type grpcService struct{}

func (grpcService) Connect(stream transport.NodeAgentService_ConnectServer) error {
	if !grpcToken(stream.Context()) {
		return status.Error(codes.Unauthenticated, "invalid node token")
	}
	first, err := stream.Recv()
	if err != nil {
		return err
	}
	if first.Register == nil || first.Register.NodeID == "" {
		return status.Error(codes.InvalidArgument, "register must be first frame")
	}
	r := first.Register
	reg.Upsert(&heartbeat.Node{NodeID: r.NodeID, Hostname: r.Hostname, Workspaces: r.Workspaces, Executors: r.Executors, Versions: r.Versions, Transports: []string{"grpc", "http"}})
	idBytes := make([]byte, 8)
	_, _ = rand.Read(idBytes)
	sessionID := hex.EncodeToString(idBytes)
	s := &grpcSession{nodeID: r.NodeID, out: make(chan *transport.ServerFrame, 16), done: make(chan struct{})}
	grpcSessions.Lock()
	if old := grpcSessions.m[r.NodeID]; old != nil {
		old.closeDone()
	}
	grpcSessions.m[r.NodeID] = s
	grpcSessions.Unlock()
	defer func() {
		grpcSessions.Lock()
		if grpcSessions.m[r.NodeID] == s {
			delete(grpcSessions.m, r.NodeID)
		}
		grpcSessions.Unlock()
		s.closeDone()
	}()
	if err := stream.Send(&transport.ServerFrame{RegisterAck: &transport.RegisterAck{SessionID: sessionID, HeartbeatIntervalMs: 15000}}); err != nil {
		return err
	}
	errCh := make(chan error, 1)
	go func() {
		for {
			select {
			case f := <-s.out:
				if err := stream.Send(f); err != nil {
					errCh <- err
					return
				}
			case <-s.done:
				return
			}
		}
	}()
	for {
		select {
		case err := <-errCh:
			return err
		default:
		}
		f, err := stream.Recv()
		if err != nil {
			return err
		}
		if f.Heartbeat != nil {
			for _, cat := range f.Heartbeat.ModelPayloads {
				reg.SetModelCatalog(r.NodeID, cat)
			}
			reg.HeartbeatWithState(r.NodeID, f.Heartbeat.Status, f.Heartbeat.DSHHealth, f.Heartbeat.ModelSummaries)
			want := reg.ConsumeWantedModels(r.NodeID)
			refresh := reg.ConsumeRefresh(r.NodeID)
			if refresh || len(want) > 0 {
				select {
				case s.out <- &transport.ServerFrame{HeartbeatAck: &transport.HeartbeatAck{Refresh: refresh, WantModels: want}}:
				default:
				}
			}
		}
		if f.ControlRPCReply != nil {
			resolveRPCWaiter(*f.ControlRPCReply)
		}
		if f.JobAck != nil {
			deliveries.AcceptAck(f.JobAck.DeliveryID)
		}
		if f.JobProgress != nil && f.JobProgress.TaskID != "" {
			if f.JobProgress.Chunk != "" {
				appendProgressChunk(f.JobProgress.TaskID, f.JobProgress.Chunk)
			} else {
				marker, _ := json.Marshal(map[string]string{"phase": f.JobProgress.Phase, "label": f.JobProgress.Message})
				appendProgressChunk(f.JobProgress.TaskID, "HERMES_EVENT: "+string(marker)+"\n")
			}
		}
		if f.JobResult != nil {
			accepted := deliveries.AcceptResult(f.JobResult.DeliveryID, session.Result{TaskID: f.JobResult.TaskID, Success: f.JobResult.Success, Output: f.JobResult.Output, Error: f.JobResult.Error})
			if accepted {
				// Mirror into the HTTP results store + journal + SSE so all lanes behave identically.
				storeJobResult(transport.ResultRequest{
					TaskID:               f.JobResult.TaskID,
					Success:              f.JobResult.Success,
					Output:               f.JobResult.Output,
					Error:                f.JobResult.Error,
					DurationMs:           f.JobResult.DurationMs,
					DSHSessionID:         f.JobResult.DSHSessionID,
					DSHWorkspaceID:       f.JobResult.DSHWorkspaceID,
					CommandCodeSessionID: f.JobResult.CommandCodeSessionID,
					OMPSessionID:         f.JobResult.OMPSessionID,
					ClaudeSessionID:      f.JobResult.ClaudeSessionID,
					AgySessionID:         f.JobResult.AgySessionID,
					LastTurnSeq:          f.JobResult.LastTurnSeq,
					Artifacts:            f.JobResult.Artifacts,
				})
				log.Printf("grpc result %s success=%v %dms", f.JobResult.TaskID, f.JobResult.Success, f.JobResult.DurationMs)
			}
			select {
			case s.out <- &transport.ServerFrame{ResultAck: &transport.ResultAck{DeliveryID: f.JobResult.DeliveryID, Accepted: accepted}}:
			default:
			}
		}
	}
}

func dispatchGRPC(req transport.DispatchRequest, nodeID string) (string, bool) {
	grpcSessions.RLock()
	s := grpcSessions.m[nodeID]
	grpcSessions.RUnlock()
	if s == nil {
		return "", false
	}
	d := deliveries.NewDelivery(req.TaskID, req.Board, req.Workspace)
	job := &transport.ServerFrame{DispatchJob: &transport.DispatchJob{DeliveryID: d.ID, Attempt: 1, TaskID: req.TaskID, Board: req.Board, Message: req.Message, Workspace: req.Workspace, Executor: req.Executor, Command: req.Command, Spawn: req.Spawn, ExecutionMode: req.ExecutionMode, NoRTK: req.NoRTK, MaxIterations: req.MaxIterations, Acceptance: req.Acceptance, Model: req.Model, Effort: req.Effort, Provider: req.Provider, PrequestNote: req.PrequestNote, DSHSessionID: req.DSHSessionID, DSHWorkspaceID: req.DSHWorkspaceID, DSHPermissionMode: req.DSHPermissionMode, CommandCodeMode: req.CommandCodeMode, HarnessKind: req.HarnessKind, CommandCodeSessionID: req.CommandCodeSessionID, OMPSessionID: req.OMPSessionID, ClaudeSessionID: req.ClaudeSessionID, AgySessionID: req.AgySessionID, LastTurnSeq: req.LastTurnSeq, LastCommentID: req.LastCommentID, RunID: req.RunID, SessionContinuation: req.SessionContinuation, ConversationID: req.ConversationID, AppendOnly: req.AppendOnly, ContextWindow: req.ContextWindow, TimeoutS: req.TimeoutS, LeaseExpiresAtUnixMs: d.ExpiresAt.UnixMilli()}}
	select {
	case s.out <- job:
		log.Printf("grpc dispatch %s -> %s delivery=%s", req.TaskID, nodeID, d.ID)
		return d.ID, true
	default:
		return "", false
	}
}

var _ = transport.GRPCServiceName
