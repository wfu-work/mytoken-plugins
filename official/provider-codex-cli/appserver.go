package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// The account and catalog requests share one CLI process and CODEX_HOME.
// A nil catalog means unavailable. A completed but empty list is authoritative.
func probeCodexAppServer(ctx context.Context, bin, sandboxDir, codexHome string, listModels bool) (*codexAppQuotaSummary, []string) {
	// A full probe already has a deadline covering login and CLI startup.
	// Keep the shorter deadline for the standalone quota refresh.
	if !listModels {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 6*time.Second)
		defer cancel()
	}

	cmd := exec.CommandContext(ctx, bin, "app-server", "--listen", "stdio://")
	cmd.Dir = sandboxDir
	cmd.Env = buildChildEnv(codexHome)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		stdin.Close()
		return nil, nil
	}
	if err := cmd.Start(); err != nil {
		return nil, nil
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Process.Signal(syscall.SIGTERM)
		kill := time.AfterFunc(1200*time.Millisecond, func() { _ = cmd.Process.Kill() })
		defer kill.Stop()
		_ = cmd.Wait()
	}()

	// An npm launcher can exit before its child closes the inherited pipes.
	stop := context.AfterFunc(ctx, func() {
		_ = stdout.Close()
		_ = stdin.Close()
	})
	defer stop()
	return readCodexAppServer(stdin, stdout, listModels)
}

func readCodexAppServer(stdin io.Writer, stdout io.Reader, listModels bool) (*codexAppQuotaSummary, []string) {
	enc := json.NewEncoder(stdin)
	send := func(id int, method string, params any) error {
		return enc.Encode(struct {
			JSONRPC string `json:"jsonrpc"`
			ID      int    `json:"id,omitempty"`
			Method  string `json:"method"`
			Params  any    `json:"params"`
		}{"2.0", id, method, params})
	}
	info := map[string]string{"name": PluginID, "version": "0.2.1"}
	if send(1, "initialize", map[string]any{"clientInfo": info}) != nil {
		return nil, nil
	}

	var acct, limits json.RawMessage
	var models []string
	pending := []string{}
	var accountDone, limitsDone bool
	modelID := 4
	modelsDone := !listModels
	seenModels := make(map[string]bool)
	seenCursors := make(map[string]bool)
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64*1024), maxJSONLLineBytes)
	for sc.Scan() {
		var env struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &env) != nil || len(env.ID) == 0 {
			continue
		}
		id, _ := strconv.Atoi(strings.Trim(string(env.ID), `"`))
		if len(env.Error) > 0 && string(env.Error) != "null" {
			env.Result = nil
		}
		switch id {
		case 1:
			if len(env.Result) == 0 || send(0, "initialized", struct{}{}) != nil {
				return nil, nil
			}
			if listModels {
				modelsDone = send(modelID, "model/list", map[string]bool{"includeHidden": false}) != nil
			}
			accountDone = send(2, "account/read", struct{}{}) != nil
			limitsDone = send(3, "account/rateLimits/read", map[string]bool{"excludeResetCreditDetails": true}) != nil
		case 2:
			accountDone, acct = true, env.Result
		case 3:
			limitsDone, limits = true, env.Result
		case modelID:
			if modelsDone {
				continue
			}
			var page struct {
				Data []struct {
					Model  string `json:"model"`
					ID     string `json:"id"`
					Hidden bool   `json:"hidden"`
				} `json:"data"`
				NextCursor string `json:"nextCursor"`
			}
			modelsDone = true
			if json.Unmarshal(env.Result, &page) != nil || page.Data == nil {
				break
			}
			for _, entry := range page.Data {
				// 'model' is the slug accepted by codex exec --model.
				slug := nonEmpty(entry.Model, entry.ID)
				if !entry.Hidden && slug != "" && !seenModels[slug] {
					seenModels[slug] = true
					pending = append(pending, slug)
				}
			}
			// Publish only a complete catalog, never a prefix on timeout or RPC error.
			if page.NextCursor == "" {
				models = pending
			} else if !seenCursors[page.NextCursor] {
				seenCursors[page.NextCursor] = true
				modelID++
				modelsDone = send(modelID, "model/list", map[string]any{"includeHidden": false, "cursor": page.NextCursor}) != nil
			}
		}
		if accountDone && limitsDone && modelsDone {
			break
		}
	}
	return parseCodexQuotaSummary(acct, limits), models
}
