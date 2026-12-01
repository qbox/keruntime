package cloudhub

import (
	"os"

	"golang.org/x/time/rate"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"

	"github.com/kubeedge/beehive/pkg/core"
	beehiveContext "github.com/kubeedge/beehive/pkg/core/context"
	hubconfig "github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/config"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/dispatcher"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/handler"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/servers"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/servers/httpserver"
	"github.com/kubeedge/kubeedge/cloud/pkg/cloudhub/servers/udsserver"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/certsync"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/client"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/informers"
	"github.com/kubeedge/kubeedge/cloud/pkg/common/modules"
	"github.com/kubeedge/kubeedge/cloud/pkg/sessionmanager"
	"github.com/kubeedge/kubeedge/pkg/apis/componentconfig/cloudcore/v1alpha1"
)

var DoneTLSTunnelCerts = make(chan bool, 1)

type cloudHub struct {
	enable               bool
	informersSyncedFuncs []cache.InformerSynced

	messageHandler  handler.Handler
	dispatcher      dispatcher.MessageDispatcher
	certificateSync *certsync.Controller
}

var _ core.Module = (*cloudHub)(nil)

func newCloudHub(modules *v1alpha1.Modules) *cloudHub {
	crdFactory := informers.GetInformersManager().GetKubeEdgeInformerFactory()
	// declare used informer
	clusterObjectSyncInformer := crdFactory.Reliablesyncs().V1alpha1().ClusterObjectSyncs()
	objectSyncInformer := crdFactory.Reliablesyncs().V1alpha1().ObjectSyncs()

	sessionManager := sessionmanager.NewSessionManager(modules)

	messageDispatcher := dispatcher.NewMessageDispatcher(
		sessionManager, objectSyncInformer.Lister(),
		clusterObjectSyncInformer.Lister(), client.GetCRDClient())

	var certificateSync *certsync.Controller
	var certificateRate *rate.Limiter
	if namespace := modules.CloudHub.DomainCertificateSyncNamespace; modules.CloudHub.Enable && namespace != "" {
		secrets := informers.GetInformersManager().GetKubeInformerFactory().Core().V1().Secrets()
		certificateSync = certsync.New(namespace, client.GetKubeClient(), secrets)
		// Bound the per-CloudCore load when many edges reconnect together. The
		// certificate stream does not block the regular per-node ACK queue.
		certificateRate = rate.NewLimiter(1000, 100)
	}
	messageHandler := handler.NewMessageHandler(
		int(hubconfig.Config.KeepaliveInterval),
		sessionManager, client.GetCRDClient(), messageDispatcher, certificateSync, certificateRate)

	ch := &cloudHub{
		enable:          modules.CloudHub.Enable,
		dispatcher:      messageDispatcher,
		messageHandler:  messageHandler,
		certificateSync: certificateSync,
	}

	ch.informersSyncedFuncs = append(ch.informersSyncedFuncs, clusterObjectSyncInformer.Informer().HasSynced)
	ch.informersSyncedFuncs = append(ch.informersSyncedFuncs, objectSyncInformer.Informer().HasSynced)
	if certificateSync != nil {
		// Do not admit edge sessions while the opted-in catalog is unreadable
		// or the initial durable registration has not completed.
		ch.informersSyncedFuncs = append(ch.informersSyncedFuncs, func() bool { return certificateSync.Snapshot() != nil })
	}

	return ch
}

func Register(modules *v1alpha1.Modules) {
	hubconfig.InitConfigure(modules.CloudHub, modules.CloudIdentity.ID)
	core.Register(newCloudHub(modules))
}

func (ch *cloudHub) Name() string {
	return modules.CloudHubModuleName
}

func (ch *cloudHub) Group() string {
	return modules.CloudHubModuleGroup
}

// Enable indicates whether enable this module
func (ch *cloudHub) Enable() bool {
	return ch.enable
}

func (ch *cloudHub) Start() {
	if ch.certificateSync != nil {
		go ch.certificateSync.Run(beehiveContext.GetContext())
	}
	if !cache.WaitForCacheSync(beehiveContext.Done(), ch.informersSyncedFuncs...) {
		klog.Errorf("unable to initialize CloudHub sync caches")
		os.Exit(1)
	}

	// start dispatch message from the cloud to edge node
	go ch.dispatcher.DispatchDownstream()

	// close check pool
	//go ch.dispatcher.CheckPools()

	// check whether the certificates exist in the local directory,
	// and then check whether certificates exist in the secret, generate if they don't exist
	if err := httpserver.PrepareAllCerts(); err != nil {
		klog.Exit(err)
	}
	// TODO: Will improve in the future
	DoneTLSTunnelCerts <- true
	close(DoneTLSTunnelCerts)

	// generate Token
	if err := httpserver.GenerateToken(); err != nil {
		klog.Exit(err)
	}

	// HttpServer mainly used to issue certificates for the edge
	go httpserver.StartHTTPServer()

	servers.StartCloudHub(ch.messageHandler)

	if hubconfig.Config.UnixSocket.Enable {
		// The uds server is only used to communicate with csi driver from kubeedge on cloud.
		// It is not used to communicate between cloud and edge.
		go udsserver.StartServer(hubconfig.Config.UnixSocket.Address)
	}
}
