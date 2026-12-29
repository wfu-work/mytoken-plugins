package sidecar_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"mytoken.dev/sdk/plugin-go/sidecar"
)

func TestServeHandlesUnknownMethodAndShutdown(t *testing.T) {
	in := strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"health","params":{}}` + "\n" +
			`{"jsonrpc":"2.0","id":2,"method":"unknown.method","params":{}}` + "\n" +
			`{"jsonrpc":"2.0","method":"shutdown"}` + "\n",
	)
	var out strings.Builder
	if err := sidecar.Serve(context.Background(), in, &out, sidecar.Handler{}); err != nil && err != io.EOF {
		t.Fatalf("Serve: %v", err)
	}
	got := out.String()
	if !strings.Contains(got, `"healthy":true`) {
		t.Fatalf("expected healthy response, got: %s", got)
	}
	if !strings.Contains(got, `-32601`) {
		t.Fatalf("expected MethodNotFound (-32601), got: %s", got)
	}
}

func TestServerHandleGatewayEvent(t *testing.T) {
	hostToPlugR, hostToPlugW := io.Pipe()
	plugToHostR, plugToHostW := io.Pipe()

	srv := sidecar.NewServer(hostToPlugR, plugToHostW, sidecar.Handler{})
	srv.HandleGatewayEvent(func(_ context.Context, ev *sidecar.IREvent, meta map[string]any) (*sidecar.HookDecision, error) {
		if ev == nil {
			return &sidecar.HookDecision{Allow: true}, nil
		}
		if ev.DeltaText == "DROP" {
			return &sidecar.HookDecision{
				Allow:     true,
				DropEvent: true,
				Meta:      map[string]any{"reason": "filtered"},
			}, nil
		}
		mut := *ev
		mut.DeltaText = strings.ReplaceAll(mut.DeltaText, "secret", "[MASKED]")
		return &sidecar.HookDecision{
			Allow:        true,
			MutatedEvent: &mut,
			Meta:         map[string]any{"req_id": meta["req_id"]},
		}, nil
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() {
		err := srv.Run(ctx)
		_ = plugToHostW.Close()
		done <- err
	}()

	reader := bufio.NewReader(plugToHostR)
	sendAndRecv := func(msg map[string]any) sidecar.RPCMessage {
		t.Helper()
		b, err := json.Marshal(msg)
		if err != nil {
			t.Fatalf("marshal request: %v", err)
		}
		if _, err := hostToPlugW.Write(append(b, '\n')); err != nil {
			t.Fatalf("write request: %v", err)
		}
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		var resp sidecar.RPCMessage
		if err := json.Unmarshal(line, &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		return resp
	}

	// 1. Mutate event text
	r1 := sendAndRecv(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "gateway.evaluate_event",
		"params": map[string]any{
			"event": sidecar.IREvent{
				Kind:      sidecar.EventPartDelta,
				PartKind:  sidecar.PartText,
				DeltaText: "hello secret",
			},
			"meta": map[string]any{"req_id": "r-42"},
		},
	})
	if r1.Error != nil {
		t.Fatalf("unexpected rpc error: %+v", r1.Error)
	}
	var dec1 sidecar.HookDecision
	if err := json.Unmarshal(r1.Result, &dec1); err != nil {
		t.Fatalf("unmarshal dec1: %v", err)
	}
	if !dec1.Allow || dec1.DropEvent || dec1.MutatedEvent == nil || dec1.MutatedEvent.DeltaText != "hello [MASKED]" {
		t.Fatalf("unexpected mutated decision: %+v (mut=%+v)", dec1, dec1.MutatedEvent)
	}
	if dec1.Meta["req_id"] != "r-42" {
		t.Fatalf("expected meta req_id=r-42, got %+v", dec1.Meta)
	}

	// 2. Drop event
	r2 := sendAndRecv(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "gateway.evaluate_event",
		"params": map[string]any{
			"event": sidecar.IREvent{
				Kind:      sidecar.EventPartDelta,
				PartKind:  sidecar.PartText,
				DeltaText: "DROP",
			},
		},
	})
	if r2.Error != nil {
		t.Fatalf("unexpected rpc error on drop: %+v", r2.Error)
	}
	var dec2 sidecar.HookDecision
	if err := json.Unmarshal(r2.Result, &dec2); err != nil {
		t.Fatalf("unmarshal dec2: %v", err)
	}
	if !dec2.Allow || !dec2.DropEvent || dec2.Meta["reason"] != "filtered" {
		t.Fatalf("unexpected drop decision: %+v", dec2)
	}

	_, _ = hostToPlugW.Write([]byte(`{"jsonrpc":"2.0","method":"shutdown"}` + "\n"))
	_ = hostToPlugW.Close()
	if err := <-done; err != nil {
		t.Fatalf("srv.Run: %v", err)
	}
}

func TestHostClientExportAndRestoreBackup(t *testing.T) {
	runCase := func(t *testing.T, granted bool) {
		t.Helper()
		hostToPlugR, hostToPlugW := io.Pipe()
		plugToHostR, plugToHostW := io.Pipe()

		var (
			mu              sync.Mutex
			exportedSnap    = []byte("ciphertext-snapshot-bytes")
			restoredSnap    []byte
			gotExported     []byte
			exportErr       error
			restoreErr      error
			writeMu         sync.Mutex
		)

		writeHostMsg := func(msg sidecar.RPCMessage) {
			msg.JSONRPC = "2.0"
			b, _ := json.Marshal(msg)
			writeMu.Lock()
			_, _ = hostToPlugW.Write(append(b, '\n'))
			writeMu.Unlock()
		}

		srv := sidecar.NewServer(hostToPlugR, plugToHostW, sidecar.Handler{
			OnInit: func(ctx context.Context, host *sidecar.HostClient, _ map[string]any) error {
				gotExported, exportErr = host.ExportBackup(ctx)
				restoreErr = host.RestoreBackup(ctx, []byte("new-encrypted-snapshot"))
				return nil
			},
		})

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		srvDone := make(chan error, 1)
		go func() {
			err := srv.Run(ctx)
			_ = plugToHostW.Close()
			srvDone <- err
		}()

		initDone := make(chan sidecar.RPCMessage, 1)
		go func() {
			br := bufio.NewReader(plugToHostR)
			for {
				line, err := br.ReadBytes('\n')
				if err != nil {
					return
				}
				var msg sidecar.RPCMessage
				if err := json.Unmarshal(line, &msg); err != nil {
					continue
				}
				if msg.Method == "" {
					initDone <- msg
					continue
				}
				switch msg.Method {
				case "host.backup_export":
					if !granted {
						writeHostMsg(sidecar.RPCMessage{
							ID:    msg.ID,
							Error: &sidecar.RPCError{Code: sidecar.CodePermissionDenied, Message: "permission backup.sync not granted"},
						})
						continue
					}
					res, _ := json.Marshal(map[string]any{"payload": exportedSnap})
					writeHostMsg(sidecar.RPCMessage{ID: msg.ID, Result: res})
				case "host.backup_restore":
					if !granted {
						writeHostMsg(sidecar.RPCMessage{
							ID:    msg.ID,
							Error: &sidecar.RPCError{Code: sidecar.CodePermissionDenied, Message: "permission backup.sync not granted"},
						})
						continue
					}
					var p struct {
						Payload []byte `json:"payload"`
					}
					_ = json.Unmarshal(msg.Params, &p)
					mu.Lock()
					restoredSnap = append([]byte(nil), p.Payload...)
					mu.Unlock()
					writeHostMsg(sidecar.RPCMessage{ID: msg.ID, Result: json.RawMessage(`{"ok":true}`)})
				}
			}
		}()

		writeHostMsg(sidecar.RPCMessage{
			ID:     json.RawMessage(`1`),
			Method: "initialize",
			Params: json.RawMessage(`{"config":{}}`),
		})

		select {
		case resp := <-initDone:
			if resp.Error != nil {
				t.Fatalf("initialize error: %+v", resp.Error)
			}
		case <-ctx.Done():
			t.Fatal("timed out waiting for initialize response")
		}

		writeHostMsg(sidecar.RPCMessage{Method: "shutdown"})
		_ = hostToPlugW.Close()
		if err := <-srvDone; err != nil {
			t.Fatalf("srv.Run: %v", err)
		}

		if granted {
			if exportErr != nil || !bytes.Equal(gotExported, exportedSnap) {
				t.Fatalf("ExportBackup granted failed: got=%q err=%v", string(gotExported), exportErr)
			}
			if restoreErr != nil {
				t.Fatalf("RestoreBackup granted failed: %v", restoreErr)
			}
			mu.Lock()
			gotRestored := string(restoredSnap)
			mu.Unlock()
			if gotRestored != "new-encrypted-snapshot" {
				t.Fatalf("expected restoredSnap='new-encrypted-snapshot', got %q", gotRestored)
			}
		} else {
			var expRPC *sidecar.RPCError
			if !errors.As(exportErr, &expRPC) || expRPC.Code != sidecar.CodePermissionDenied {
				t.Fatalf("expected CodePermissionDenied on ExportBackup, got %v", exportErr)
			}
			var restRPC *sidecar.RPCError
			if !errors.As(restoreErr, &restRPC) || restRPC.Code != sidecar.CodePermissionDenied {
				t.Fatalf("expected CodePermissionDenied on RestoreBackup, got %v", restoreErr)
			}
		}
	}

	t.Run("granted", func(t *testing.T) { runCase(t, true) })
	t.Run("denied", func(t *testing.T) { runCase(t, false) })
}
