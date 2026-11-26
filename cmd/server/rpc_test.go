package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"node-agent/internal/heartbeat"
	"node-agent/internal/transport"
)

func TestControlRPCNonBlockingAndHeartbeatModelsAndSSE(t *testing.T) {
	reg = heartbeat.New(45 * time.Second)
	tokenResolver = func() string { return "" }
	httpTokenResolver = func() string { return "" }

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	gs := grpc.NewServer(grpc.ForceServerCodec(transport.Codec{}))
	transport.RegisterNodeAgentServiceServer(gs, grpcService{})
	go gs.Serve(lis)
	defer gs.Stop()

	conn, err := grpc.DialContext(context.Background(), lis.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.ForceCodec(transport.Codec{})),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	stream, err := transport.NewNodeAgentServiceClient(conn).Connect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&transport.WorkerFrame{
		Register: &transport.RegisterFrame{
			NodeID:     "mac-rpc",
			Hostname:   "mac",
			Workspaces: []string{"/Users/dev/app"},
			Executors:  []string{"agy", "dsh", "exec"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	ack, err := stream.Recv()
	if err != nil || ack.RegisterAck == nil {
		t.Fatalf("register ack: %v", err)
	}

	// 1. Send HeartbeatFrame with ModelPayloads and verify WantModels / ModelCatalog sync.
	if err := stream.Send(&transport.WorkerFrame{
		Heartbeat: &transport.HeartbeatFrame{
			NodeID: "mac-rpc",
			Status: "busy",
			ModelPayloads: map[string]heartbeat.ModelCatalog{
				"dsh:headless": {
					Executor: "dsh",
					Profile:  "headless",
					Source:   "probed",
					ETag:     "etag-1",
					Models: []heartbeat.ModelEntry{
						{Value: "deepseek/deepseek-v4-pro", Label: "DeepSeek V4 Pro"},
					},
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cat, ok := reg.ModelCatalog("mac-rpc", "dsh:headless"); ok && len(cat.Models) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cat, ok := reg.ModelCatalog("mac-rpc", "dsh:headless")
	if !ok || len(cat.Models) != 1 || cat.Models[0].Value != "deepseek/deepseek-v4-pro" {
		t.Fatalf("expected gRPC heartbeat model catalog, got ok=%v cat=%+v", ok, cat)
	}

	// 2. Test POST /api/rpc concurrently while worker reports busy.
	r := chi.NewRouter()
	registerRPCRoutes(r)
	srv := httptest.NewServer(r)
	defer srv.Close()

	// Worker goroutine handles ControlRPC frames immediately.
	go func() {
		for {
			f, err := stream.Recv()
			if err != nil {
				return
			}
			if f.ControlRPC != nil {
				_ = stream.Send(&transport.WorkerFrame{
					ControlRPCReply: &transport.ControlRPCResponse{
						RPCID:  f.ControlRPC.RPCID,
						OK:     true,
						Output: "main\n",
					},
				})
			}
		}
	}()

	rpcBody, _ := json.Marshal(transport.ControlRPCRequest{
		Op:        "exec",
		Workspace: "/Users/dev/app",
		Argv:      []string{"git", "branch"},
	})
	start := time.Now()
	resp, err := http.Post(srv.URL+"/api/rpc", "application/json", bytes.NewReader(rpcBody))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200 from /api/rpc, got %d", resp.StatusCode)
	}
	var rpcResp transport.ControlRPCResponse
	if err := json.NewDecoder(resp.Body).Decode(&rpcResp); err != nil {
		t.Fatal(err)
	}
	if !rpcResp.OK || rpcResp.Output != "main\n" {
		t.Fatalf("unexpected rpcResp: %+v", rpcResp)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("control rpc took too long: %s", time.Since(start))
	}

	// 3. Test SSE /api/events/{task_id} streams progress and terminal result.
	sseResp, err := http.Get(srv.URL + "/api/events/t_sse1")
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()

	go func() {
		time.Sleep(30 * time.Millisecond)
		appendProgressChunk("t_sse1", "chunk-1\n")
		time.Sleep(20 * time.Millisecond)
		storeJobResult(transport.ResultRequest{
			TaskID:  "t_sse1",
			Success: true,
			Output:  "chunk-1\ndone",
		})
	}()

	scanner := bufio.NewScanner(sseResp.Body)
	var gotProgress, gotResult bool
	for scanner.Scan() {
		line := scanner.Text()
		if strings.Contains(line, "event: progress") {
			gotProgress = true
		}
		if strings.Contains(line, "event: result") {
			gotResult = true
			break
		}
	}
	if !gotProgress || !gotResult {
		t.Fatalf("expected both SSE progress and result events, got progress=%v result=%v", gotProgress, gotResult)
	}
}
