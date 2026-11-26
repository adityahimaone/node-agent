package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"node-agent/internal/transport"
)

// controlRPCSem bounds concurrent Control RPC executions so git/file/codegraph/stage_files
// calls run immediately in parallel without ever blocking behind a long-running AI job.
var controlRPCSem = make(chan struct{}, 8)

func executeControlRPC(req transport.ControlRPCRequest) transport.ControlRPCResponse {
	started := time.Now()
	resp := transport.ControlRPCResponse{RPCID: req.RPCID}

	controlRPCSem <- struct{}{}
	defer func() { <-controlRPCSem }()

	timeout := time.Duration(req.TimeoutMs) * time.Millisecond
	if timeout <= 0 {
		timeout = 15 * time.Second
	}
	if timeout < 1*time.Second {
		timeout = 1 * time.Second
	}
	if timeout > 60*time.Second {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	switch strings.ToLower(strings.TrimSpace(req.Op)) {
	case "exec", "":
		res := runControlExec(ctx, req)
		res.RPCID = req.RPCID
		res.DurationMs = time.Since(started).Milliseconds()
		return res

	case "stage_files":
		if strings.TrimSpace(req.Workspace) == "" {
			resp.Error = "workspace required for stage_files"
			resp.DurationMs = time.Since(started).Milliseconds()
			return resp
		}
		if st, err := os.Stat(req.Workspace); err != nil || !st.IsDir() {
			resp.Error = fmt.Sprintf("workspace not found: %s", req.Workspace)
			resp.DurationMs = time.Since(started).Milliseconds()
			return resp
		}
		staged := 0
		for _, f := range req.Files {
			target, err := resolveInWorkspace(req.Workspace, f.RelPath)
			if err != nil {
				resp.Error = err.Error()
				resp.DurationMs = time.Since(started).Milliseconds()
				return resp
			}
			raw, err := base64.StdEncoding.DecodeString(f.DataBase64)
			if err != nil {
				resp.Error = fmt.Sprintf("decode %s: %v", f.RelPath, err)
				resp.DurationMs = time.Since(started).Milliseconds()
				return resp
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				resp.Error = fmt.Sprintf("mkdir %s: %v", f.RelPath, err)
				resp.DurationMs = time.Since(started).Milliseconds()
				return resp
			}
			mode := os.FileMode(0o644)
			if f.Mode != 0 {
				mode = os.FileMode(f.Mode)
			}
			if err := os.WriteFile(target, raw, mode); err != nil {
				resp.Error = fmt.Sprintf("write %s: %v", f.RelPath, err)
				resp.DurationMs = time.Since(started).Milliseconds()
				return resp
			}
			staged++
		}
		resp.OK = true
		resp.Output = fmt.Sprintf("staged %d file(s)", staged)
		resp.DurationMs = time.Since(started).Milliseconds()
		return resp

	case "probe_bins":
		installed := make(map[string]bool, len(req.Bins))
		versions := make(map[string]string, len(req.Bins))
		for _, rawName := range req.Bins {
			name := strings.TrimSpace(rawName)
			if name == "" {
				continue
			}
			var bin string
			if strings.EqualFold(name, "commandcode") {
				bin = commandCodeBin()
			} else {
				bin = findBin(name)
			}
			if bin == "" {
				installed[name] = false
				continue
			}
			installed[name] = true
			pctx, pcancel := context.WithTimeout(ctx, 4*time.Second)
			cmd := commandFor(pctx, bin, "--version")
			if strings.EqualFold(name, "dsh") {
				cmd.Env = dshCommandEnv()
			} else {
				cmd.Env = nodeLauncherEnv()
			}
			out, err := cmd.CombinedOutput()
			pcancel()
			versions[name] = probeVersion(out, err, false)
		}
		resp.OK = true
		resp.Installed = installed
		resp.Versions = versions
		resp.DurationMs = time.Since(started).Milliseconds()
		return resp

	case "http_proxy":
		var proxyReq struct {
			Method string `json:"method"`
			Port   int    `json:"port"`
			Path   string `json:"path"`
		}
		if err := json.Unmarshal([]byte(req.Command), &proxyReq); err != nil || proxyReq.Port < 1 || proxyReq.Port > 65535 {
			resp.Error = "invalid http_proxy request"
			resp.DurationMs = time.Since(started).Milliseconds()
			return resp
		}
		if proxyReq.Method == "" {
			proxyReq.Method = http.MethodGet
		}
		target := fmt.Sprintf("http://127.0.0.1:%d%s", proxyReq.Port, proxyReq.Path)
		hreq, err := http.NewRequestWithContext(ctx, proxyReq.Method, target, nil)
		if err != nil {
			resp.Error = err.Error()
			resp.DurationMs = time.Since(started).Milliseconds()
			return resp
		}
		hresp, err := (&http.Client{Timeout: timeout}).Do(hreq)
		if err != nil {
			resp.Error = err.Error()
			resp.DurationMs = time.Since(started).Milliseconds()
			return resp
		}
		body, _ := io.ReadAll(io.LimitReader(hresp.Body, 4<<20))
		hresp.Body.Close()
		outJSON, _ := json.Marshal(map[string]any{
			"status":       hresp.StatusCode,
			"content_type": hresp.Header.Get("Content-Type"),
			"body_base64":  base64.StdEncoding.EncodeToString(body),
		})
		resp.OK = true
		resp.Output = string(outJSON)
		resp.DurationMs = time.Since(started).Milliseconds()
		return resp

	default:
		resp.Error = fmt.Sprintf("unknown rpc op %q", req.Op)
		resp.DurationMs = time.Since(started).Milliseconds()
		return resp
	}
}

func runControlExec(ctx context.Context, req transport.ControlRPCRequest) transport.ControlRPCResponse {
	var resp transport.ControlRPCResponse
	ws := strings.TrimSpace(req.Workspace)
	if ws != "" {
		if st, err := os.Stat(ws); err != nil || !st.IsDir() {
			resp.Error = fmt.Sprintf("workspace not found: %s", ws)
			resp.ExitCode = 1
			return resp
		}
	}

	var cmd *exec.Cmd
	if len(req.Argv) > 0 {
		bin := req.Argv[0]
		if !filepath.IsAbs(bin) {
			if resolved := findBin(bin); resolved != "" {
				bin = resolved
			}
		}
		cmd = commandFor(ctx, bin, req.Argv[1:]...)
		cmd.Env = mergeProcessEnv(nodeLauncherEnv(), req.Env)
	} else if strings.TrimSpace(req.Command) != "" {
		shell, flag := "bash", "-lc"
		if runtime.GOOS == "windows" {
			shell, flag = "cmd", "/c"
		}
		cmd = exec.CommandContext(ctx, shell, flag, req.Command)
		cmd.Env = mergeProcessEnv(nodeLauncherEnv(), req.Env)
	} else {
		resp.Error = "exec requires argv or command"
		resp.ExitCode = 1
		return resp
	}
	if ws != "" {
		cmd.Dir = ws
	}

	out, err := cmd.CombinedOutput()
	resp.Output = string(out)
	if err == nil {
		resp.OK = true
		resp.ExitCode = 0
		return resp
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		resp.ExitCode = exitErr.ExitCode()
	} else {
		resp.ExitCode = 1
	}
	resp.Error = err.Error()
	return resp
}

func mergeProcessEnv(base []string, extra map[string]string) []string {
	if len(extra) == 0 {
		return base
	}
	out := make([]string, 0, len(base)+len(extra))
	out = append(out, base...)
	for k, v := range extra {
		if strings.TrimSpace(k) != "" {
			out = append(out, k+"="+v)
		}
	}
	return out
}

// pollRPCLoop handles non-blocking Control RPCs over HTTP when gRPC is inactive.
func pollRPCLoop(ctx context.Context, server, nodeID string) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, server+"/api/nodes/"+nodeID+"/rpc/poll", nil)
		if agentToken != "" {
			req.Header.Set("X-Node-Agent-Token", agentToken)
		}
		resp, err := pollClient.Do(req)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}
		if resp.StatusCode == http.StatusNoContent {
			resp.Body.Close()
			continue
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
			continue
		}
		var rpcReq transport.ControlRPCRequest
		err = json.NewDecoder(resp.Body).Decode(&rpcReq)
		resp.Body.Close()
		if err != nil {
			continue
		}
		go func(r transport.ControlRPCRequest) {
			reply := executeControlRPC(r)
			_ = postJSON(server+"/api/nodes/"+nodeID+"/rpc/reply", reply)
		}(rpcReq)
	}
}
