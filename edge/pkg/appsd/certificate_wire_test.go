package appsd

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/kubeedge/beehive/pkg/core/model"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/certsync"
	"github.com/kubeedge/kubeedge/cloud/pkg/edgecontroller/constants"
	appsdmodel "github.com/kubeedge/kubeedge/edge/pkg/appsd/model"
)

func TestAppSDReadsStandardTLSSecretFromCloudWire(t *testing.T) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "certificates", Name: "tls", UID: "tls-uid", ResourceVersion: "1",
			Labels: map[string]string{constants.ConfigType: constants.Native, constants.AppName: "app", constants.Domain: "example.com"},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{corev1.TLSCertKey: []byte("test-certificate"), corev1.TLSPrivateKeyKey: []byte("test-private-key"), "cert": []byte("incomplete-appsd-pair")},
	}
	client := fake.NewSimpleClientset(secret)
	factory := informers.NewSharedInformerFactory(client, 0)
	informer := factory.Core().V1().Secrets()
	controller := certsync.New("cert-catalog", client, informer, certsync.WithSourceNamespaces([]string{secret.Namespace}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	defer func() { cancel(); <-done }()
	go func() {
		defer close(done)
		controller.Run(ctx)
	}()
	factory.Start(ctx.Done())
	if err := wait.PollImmediate(10*time.Millisecond, 5*time.Second, func() (bool, error) {
		return controller.Snapshot() != nil, nil
	}); err != nil {
		t.Fatal(err)
	}

	called := false
	err := controller.Snapshot().DeliverNodeSource("edge", certsync.SourceID{Namespace: secret.Namespace, Name: secret.Name}, false, func(msg *model.Message) error {
		called = true
		wire, err := msg.GetContentData()
		if err != nil {
			return err
		}
		data, err := formatSecretResp([]string{string(wire)})
		if err != nil {
			return err
		}
		var response appsdmodel.DomainCertResponse
		if err := ConvertMapToResponseStruct(data, &response); err != nil {
			return err
		}
		if response.Cert != "test-certificate" || response.Key != "test-private-key" {
			t.Error("AppSD response did not contain the complete TLS pair")
		}
		return nil
	})
	if err != nil || !called {
		t.Fatalf("certificate delivery not exercised: %v", err)
	}
}
