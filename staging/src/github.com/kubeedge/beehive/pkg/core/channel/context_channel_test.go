package channel

import (
	"testing"
	"time"

	"github.com/kubeedge/beehive/pkg/core/model"
)

func TestSendSyncKeepsEarlyResponse(t *testing.T) {
	requests := make(chan model.Message)
	ctx := &Context{
		channels:     map[string]chan model.Message{"receiver": requests},
		anonChannels: make(map[string]chan model.Message),
	}
	request := model.NewMessage("")
	type result struct {
		response model.Message
		err      error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := ctx.SendSync("receiver", *request, 2*time.Second)
		done <- result{resp, err}
	}()

	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	timeout := time.NewTimer(time.Second)
	defer timeout.Stop()
	for {
		ctx.anonChsLock.RLock()
		registered := ctx.anonChannels[request.GetID()] != nil
		ctx.anonChsLock.RUnlock()
		if registered {
			break
		}
		select {
		case <-ticker.C:
		case <-timeout.C:
			t.Fatal("SendSync did not register a response channel")
		}
	}
	// SendSync is still blocked sending the request and cannot yet receive.
	ctx.SendResp(*model.NewMessage(request.GetID()).FillBody("first"))
	ctx.SendResp(*model.NewMessage(request.GetID()).FillBody("duplicate"))
	select {
	case <-requests:
	case <-timeout.C:
		t.Fatal("SendSync did not send the request")
	}
	select {
	case got := <-done:
		if got.err != nil || got.response.GetContent() != "first" {
			t.Fatalf("expected first reply, got %v (%v)", got.response.GetContent(), got.err)
		}
	case <-timeout.C:
		t.Fatal("early response was dropped")
	}
}
