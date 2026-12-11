package client

import (
	"strings"
	"testing"

	"github.com/kubeedge/beehive/pkg/core/model"
)

type secretQuerySender func(*model.Message) (*model.Message, error)

func (s secretQuerySender) SendSync(msg *model.Message) (*model.Message, error) { return s(msg) }
func (s secretQuerySender) Send(_ *model.Message)                               {}

func TestSecretQueryResponseErrorReturnsReason(t *testing.T) {
	const reason = "certificate Secret changed or its journal is not ready; retry the query"
	sender := secretQuerySender(func(req *model.Message) (*model.Message, error) {
		if req.GetResource() != "default/secret/media" || req.GetOperation() != model.QueryOperation {
			t.Fatalf("unexpected query: %s", req.String())
		}
		return model.NewMessage(req.GetID()).SetResourceOperation(req.GetResource(), model.ResponseErrorOperation).
			FillBody(reason), nil
	})
	secret, err := newSecrets("default", sender).Get("media")
	if secret != nil || err == nil || !strings.Contains(err.Error(), reason) {
		t.Fatalf("expected retry reason, got Secret=%v, err=%v", secret, err)
	}
}
