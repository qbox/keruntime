/*
Copyright 2022 The KubeEdge Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

   http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package sessionmanager

import (
	"fmt"
	"testing"

	"github.com/golang/mock/gomock"
	session2 "github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/session"
	"github.com/kubeedge/kubeedge/pkg/apis/componentconfig/cloudcore/v1alpha1"

	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common"
	tf "github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/common/testing"
	"github.com/kubeedge/kubeedge/pkg/client/clientset/versioned/fake"
	mockcon "github.com/kubeedge/viaduct/pkg/conn/testing"
)

func TestGetAddSession(t *testing.T) {
	client := &fake.Clientset{}
	nmp := common.InitNodeMessagePool(tf.TestNodeID)
	mockController := gomock.NewController(t)
	mockConn := mockcon.NewMockConnection(mockController)
	session := session2.NewNodeSession(tf.TestNodeID, tf.TestProjectID, tf.TestCloudID, mockConn, tf.KeepaliveInterval, nmp, client)
	conf := v1alpha1.NewDefaultCloudCoreConfig()

	manager := NewSessionManager(conf.Modules)
	manager.AddSession(session)

	actualSession, exist := manager.GetSession(tf.TestNodeID)
	if !exist {
		t.Errorf("expected session exist but got not found")
	}
	if actualSession != session {
		t.Errorf("expected: %#v, got: %#v", session, actualSession)
	}
}

func TestDeleteSession(t *testing.T) {
	client := &fake.Clientset{}
	nmp := common.InitNodeMessagePool(tf.TestNodeID)
	mockController := gomock.NewController(t)
	mockConn := mockcon.NewMockConnection(mockController)
	session := session2.NewNodeSession(tf.TestNodeID, tf.TestProjectID, tf.TestCloudID, mockConn, tf.KeepaliveInterval, nmp, client)
	conf := v1alpha1.NewDefaultCloudCoreConfig()

	manager := NewSessionManager(conf.Modules)
	manager.AddSession(session)
	manager.DeleteSession(session)

	_, exist := manager.GetSession(tf.TestNodeID)
	if exist {
		t.Errorf("expected session not exist but got it")
	}
}

func TestReplacedSessionCannotRemoveCurrentOwner(t *testing.T) {
	client := fake.NewSimpleClientset()
	mocks := gomock.NewController(t)
	oldConn := mockcon.NewMockConnection(mocks)
	newConn := mockcon.NewMockConnection(mocks)
	oldConn.EXPECT().Close().Return(nil)
	newConn.EXPECT().Close().Return(nil)

	old := session2.NewNodeSession(tf.TestNodeID, tf.TestProjectID, tf.TestCloudID, oldConn, tf.KeepaliveInterval, common.InitNodeMessagePool(tf.TestNodeID), client)
	current := session2.NewNodeSession(tf.TestNodeID, tf.TestProjectID, tf.TestCloudID, newConn, tf.KeepaliveInterval, common.InitNodeMessagePool(tf.TestNodeID), client)
	defer current.Terminating()
	manager := NewSessionManager(v1alpha1.NewDefaultCloudCoreConfig().Modules)
	manager.AddSession(old)
	manager.AddSession(current)

	if manager.DeleteSession(old) {
		t.Fatal("replaced session was still registered")
	}
	if got, _ := manager.GetSession(tf.TestNodeID); got != current || manager.NodeNumber != 1 {
		t.Fatalf("old connection removed its replacement: session=%v, count=%d", got, manager.NodeNumber)
	}
	if !manager.DeleteSession(current) || manager.NodeNumber != 0 {
		t.Fatal("failed to remove the current connection")
	}
}

type limitTestSession struct {
	NodeSession
	id string
}

func (s *limitTestSession) GetNodeID() string { return s.id }

func TestConcurrentAdmissionsRespectNodeLimit(t *testing.T) {
	const contenders = 32
	manager := NewSessionManager(v1alpha1.NewDefaultCloudCoreConfig().Modules)
	manager.NodeLimit = 1
	start := make(chan struct{})
	results := make(chan bool, contenders)
	for i := 0; i < contenders; i++ {
		go func(i int) {
			<-start
			results <- manager.AddSession(&limitTestSession{id: fmt.Sprintf("node-%d", i)})
		}(i)
	}
	close(start)
	admitted := 0
	for i := 0; i < contenders; i++ {
		if <-results {
			admitted++
		}
	}
	if admitted != 1 || manager.NodeNumber != 1 {
		t.Fatalf("admitted=%d, counted=%d; want one session", admitted, manager.NodeNumber)
	}
}

func TestManager_KeepAliveMessage(t *testing.T) {
	client := &fake.Clientset{}
	nmp := common.InitNodeMessagePool(tf.TestNodeID)
	mockController := gomock.NewController(t)
	mockConn := mockcon.NewMockConnection(mockController)
	session := session2.NewNodeSession(tf.TestNodeID, tf.TestProjectID, tf.TestCloudID, mockConn, tf.KeepaliveInterval, nmp, client)
	conf := v1alpha1.NewDefaultCloudCoreConfig()

	manager := NewSessionManager(conf.Modules)
	manager.AddSession(session)

	err := manager.KeepAliveMessage(tf.TestNodeID)
	if err != nil {
		t.Errorf("expected no err but got err %v", err)
	}

	err = manager.KeepAliveMessage("no-found-node")
	if err == nil {
		t.Errorf("expected err but got nil")
	}
}

func TestManager_ReceiveMessageAck(t *testing.T) {
	client := &fake.Clientset{}
	nmp := common.InitNodeMessagePool(tf.TestNodeID)
	mockController := gomock.NewController(t)
	mockConn := mockcon.NewMockConnection(mockController)
	session := session2.NewNodeSession(tf.TestNodeID, tf.TestProjectID, tf.TestCloudID, mockConn, tf.KeepaliveInterval, nmp, client)
	conf := v1alpha1.NewDefaultCloudCoreConfig()

	manager := NewSessionManager(conf.Modules)
	manager.AddSession(session)

	err := manager.ReceiveMessageAck(tf.TestNodeID, "a3a93951-a717-4951-a7ad-f0b6b50d14ac")
	if err != nil {
		t.Errorf("expected no err but got err %v", err)
	}

	err = manager.ReceiveMessageAck("no-found-node", "a3a93951-a717-4951-a7ad-f0b6b50d14ac")
	if err == nil {
		t.Errorf("expected err but got nil")
	}
}
