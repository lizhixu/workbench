package rpc

import (
	"context"
	"testing"
	"time"

	"watchman/proto/agentpb"
)

func TestDeleteAgentUnbindsHubAndTokens(t *testing.T) {
	r := NewRegistry(t.TempDir(), nil)
	tok := r.IssueEnrollToken()
	hub, resp, err := r.Register(context.Background(), &agentpb.RegisterRequest{
		EnrollToken: tok,
		Hostname:    "host-del",
	}, "")
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	hub.MockConnectForTest()
	if hub.IsClosed() {
		t.Fatal("expected connected hub to report IsClosed() == false")
	}

	if err := r.DeleteAgent(resp.GetAgentId()); err != nil {
		t.Fatalf("DeleteAgent: %v", err)
	}

	select {
	case <-hub.Done():
	case <-time.After(time.Second):
		t.Fatal("DeleteAgent did not close hub.Done()")
	}
	if !hub.IsClosed() {
		t.Error("expected hub.IsClosed() == true after DeleteAgent")
	}
	if r.GetAgent(resp.GetAgentId()) != nil {
		t.Error("expected agent to be removed from registry")
	}
	if r.Hub(resp.GetAgentId()) != nil {
		t.Error("expected hub to be removed from registry")
	}
	if _, _, err := r.Register(context.Background(), &agentpb.RegisterRequest{
		AgentId: resp.GetAgentId(),
	}, "Bearer "+resp.GetAuthToken()); err == nil {
		t.Error("expected deleted agent's auth token to be rejected")
	}
}
