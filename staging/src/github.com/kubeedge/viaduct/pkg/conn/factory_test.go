package conn

import (
	"reflect"
	"testing"

	"github.com/golang/mock/gomock"
	"github.com/gorilla/websocket"

	"github.com/kubeedge/viaduct/mocks"
	"github.com/kubeedge/viaduct/pkg/api"
	"github.com/kubeedge/viaduct/pkg/lane"
)

// TestNewConnection is function to test NewConnection().
func TestNewConnection(t *testing.T) {
	mockCtrl := gomock.NewController(t)
	wsConn := &websocket.Conn{}
	tests := []struct {
		name string
		opts *ConnectionOptions
		want Connection
	}{
		{
			name: "TestQuic",
			opts: &ConnectionOptions{
				ConnType: api.ProtocolTypeQuic,
				Base:     mocks.NewMockSession(mockCtrl),
				CtrlLane: lane.NewLane(api.ProtocolTypeQuic, mocks.NewMockStream(mockCtrl)),
			},
			want: &QuicConnection{},
		},
		{
			name: "TestWS",
			opts: &ConnectionOptions{ConnType: api.ProtocolTypeWS, Base: wsConn, Handler: nil},
			want: &WSConnection{},
		},
		{
			name: "TestDefault",
			opts: &ConnectionOptions{ConnType: "default"},
			want: nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := NewConnection(tt.opts); reflect.TypeOf(got) != reflect.TypeOf(tt.want) {
				t.Errorf("NewConnection() = %v, want %v", got, tt.want)
			}
		})
	}
}
