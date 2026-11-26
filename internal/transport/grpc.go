package transport

import (
	"context"
	"io"

	"google.golang.org/grpc"
	"node-agent/internal/heartbeat"
)

const GRPCServiceName = "nodeagent.v1.NodeAgentService"

type RegisterFrame struct {
	NodeID     string               `json:"node_id"`
	Hostname   string               `json:"hostname"`
	Version    string               `json:"version"`
	Workspaces []string             `json:"workspaces"`
	Executors  []string             `json:"executors,omitempty"`
	Versions   map[string]string    `json:"versions,omitempty"`
	DSHHealth  *heartbeat.DSHHealth `json:"dsh_health,omitempty"`
	Transports []string             `json:"transports,omitempty"`
}
type HeartbeatFrame struct {
	NodeID         string                            `json:"node_id"`
	Status         string                            `json:"status"`
	DSHHealth      *heartbeat.DSHHealth              `json:"dsh_health,omitempty"`
	ModelSummaries map[string]heartbeat.ModelSummary `json:"model_summaries,omitempty"`
	ModelPayloads  map[string]heartbeat.ModelCatalog `json:"model_payloads,omitempty"`
}
type HeartbeatAck struct {
	Refresh    bool     `json:"refresh,omitempty"`
	WantModels []string `json:"want_models,omitempty"`
}
type JobAck struct {
	DeliveryID string `json:"delivery_id"`
	Accepted   bool   `json:"accepted"`
	Reason     string `json:"reason,omitempty"`
}
type JobProgress struct {
	DeliveryID string `json:"delivery_id"`
	TaskID     string `json:"task_id"`
	Phase      string `json:"phase"`
	Message    string `json:"message"`
	Chunk      string `json:"chunk,omitempty"`
}
type JobResult struct {
	DeliveryID     string `json:"delivery_id"`
	TaskID         string `json:"task_id"`
	Success        bool   `json:"success"`
	Output         string `json:"output"`
	Error          string `json:"error,omitempty"`
	DurationMs     int64  `json:"duration_ms"`
	DSHSessionID   string `json:"dsh_session_id,omitempty"`
	DSHWorkspaceID string `json:"dsh_workspace_id,omitempty"`
	// CommandCodeSessionID and OMPSessionID carry non-dsh harness continuity.
	// Without them a continuation would arrive with no session to resume.
	CommandCodeSessionID string `json:"commandcode_session_id,omitempty"`
	OMPSessionID         string `json:"omp_session_id,omitempty"`
	ClaudeSessionID      string `json:"claude_session_id,omitempty"`
	AgySessionID         string `json:"agy_session_id,omitempty"`
	LastTurnSeq          *int64 `json:"last_turn_seq,omitempty"`
	// Artifacts mirrors ResultRequest.Artifacts so the gRPC lane carries the
	// same evidence as the HTTP lane — otherwise which transport a node
	// negotiated would decide whether a card arrives with screenshots.
	Artifacts []Artifact `json:"artifacts,omitempty"`
}
type WorkerFrame struct {
	Register        *RegisterFrame      `json:"register,omitempty"`
	Heartbeat       *HeartbeatFrame     `json:"heartbeat,omitempty"`
	JobAck          *JobAck             `json:"job_ack,omitempty"`
	JobProgress     *JobProgress        `json:"job_progress,omitempty"`
	JobResult       *JobResult          `json:"job_result,omitempty"`
	ControlRPCReply *ControlRPCResponse `json:"control_rpc_reply,omitempty"`
}
type RegisterAck struct {
	SessionID           string `json:"session_id"`
	HeartbeatIntervalMs int64  `json:"heartbeat_interval_ms"`
}
type DispatchJob struct {
	DeliveryID           string `json:"delivery_id"`
	Attempt              uint32 `json:"attempt"`
	TaskID               string `json:"task_id"`
	Board                string `json:"board"`
	Message              string `json:"message"`
	Workspace            string `json:"workspace"`
	Executor             string     `json:"executor"`
	Command              string     `json:"command"`
	Spawn                *SpawnSpec `json:"spawn,omitempty"`
	ExecutionMode        string     `json:"execution_mode,omitempty"`
	NoRTK                bool   `json:"no_rtk,omitempty"`
	MaxIterations        int    `json:"max_iterations,omitempty"`
	Acceptance           string `json:"acceptance,omitempty"`
	Model                string `json:"model"`
	Effort               string `json:"effort,omitempty"`
	Provider             string `json:"provider"`
	PrequestNote         string `json:"prequest_note"`
	DSHSessionID         string `json:"dsh_session_id,omitempty"`
	DSHWorkspaceID       string `json:"dsh_workspace_id,omitempty"`
	HarnessKind          string `json:"harness_kind,omitempty"`
	CommandCodeSessionID string `json:"commandcode_session_id,omitempty"`
	OMPSessionID         string `json:"omp_session_id,omitempty"`
	ClaudeSessionID      string `json:"claude_session_id,omitempty"`
	AgySessionID         string `json:"agy_session_id,omitempty"`
	LastTurnSeq          *int64 `json:"last_turn_seq,omitempty"`
	LastCommentID        *int64 `json:"last_comment_id,omitempty"`
	RunID                string `json:"run_id,omitempty"`
	SessionContinuation  bool   `json:"session_continuation,omitempty"`
	LeaseExpiresAtUnixMs int64  `json:"lease_expires_at_unix_ms"`
	// Persistent chat fields. ConversationID empty => server/agent auto-resolves
	// per workspace. AppendOnly=false means reset context before this message.
	ConversationID    string `json:"conversation_id,omitempty"`
	AppendOnly        bool   `json:"append_only,omitempty"`
	ContextWindow     int    `json:"context_window,omitempty"`
	DSHPermissionMode string `json:"dsh_permission_mode,omitempty"`
	CommandCodeMode   string `json:"commandcode_mode,omitempty"`
	TimeoutS          int    `json:"timeout_s,omitempty"`
}
type ResultAck struct {
	DeliveryID string `json:"delivery_id"`
	Accepted   bool   `json:"accepted"`
}
type ServerNotice struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}
type ServerFrame struct {
	RegisterAck  *RegisterAck       `json:"register_ack,omitempty"`
	HeartbeatAck *HeartbeatAck      `json:"heartbeat_ack,omitempty"`
	DispatchJob  *DispatchJob       `json:"dispatch_job,omitempty"`
	ResultAck    *ResultAck         `json:"result_ack,omitempty"`
	Notice       *ServerNotice      `json:"notice,omitempty"`
	ControlRPC   *ControlRPCRequest `json:"control_rpc,omitempty"`
}

type NodeAgentServiceClient interface {
	Connect(context.Context, ...grpc.CallOption) (NodeAgentService_ConnectClient, error)
}
type nodeAgentClient struct{ cc grpc.ClientConnInterface }
type NodeAgentService_ConnectClient interface {
	grpc.ClientStream
	Send(*WorkerFrame) error
	Recv() (*ServerFrame, error)
}
type connectClient struct{ grpc.ClientStream }

func (c *connectClient) Send(v *WorkerFrame) error { return c.SendMsg(v) }
func (c *connectClient) Recv() (*ServerFrame, error) {
	v := new(ServerFrame)
	if err := c.RecvMsg(v); err != nil {
		return nil, err
	}
	return v, nil
}
func NewNodeAgentServiceClient(cc grpc.ClientConnInterface) NodeAgentServiceClient {
	return &nodeAgentClient{cc: cc}
}
func (c *nodeAgentClient) Connect(ctx context.Context, opts ...grpc.CallOption) (NodeAgentService_ConnectClient, error) {
	s, err := c.cc.NewStream(ctx, &grpc.StreamDesc{StreamName: "Connect", ServerStreams: true, ClientStreams: true}, "/"+GRPCServiceName+"/Connect", opts...)
	if err != nil {
		return nil, err
	}
	return &connectClient{s}, nil
}

type NodeAgentServiceServer interface {
	Connect(NodeAgentService_ConnectServer) error
}
type NodeAgentService_ConnectServer interface {
	grpc.ServerStream
	Send(*ServerFrame) error
	Recv() (*WorkerFrame, error)
}
type connectServer struct{ grpc.ServerStream }

func (s *connectServer) Send(v *ServerFrame) error { return s.SendMsg(v) }
func (s *connectServer) Recv() (*WorkerFrame, error) {
	v := new(WorkerFrame)
	if err := s.RecvMsg(v); err != nil {
		return nil, err
	}
	return v, nil
}
func RegisterNodeAgentServiceServer(s grpc.ServiceRegistrar, srv NodeAgentServiceServer) {
	s.RegisterService(&grpc.ServiceDesc{ServiceName: GRPCServiceName, HandlerType: (*NodeAgentServiceServer)(nil), Streams: []grpc.StreamDesc{{StreamName: "Connect", Handler: connectHandler, ServerStreams: true, ClientStreams: true}}}, srv)
}
func connectHandler(srv interface{}, stream grpc.ServerStream) error {
	return srv.(NodeAgentServiceServer).Connect(&connectServer{stream})
}

var _ = io.EOF
