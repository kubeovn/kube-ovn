package daemon

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	listerv1 "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	kubeovnfake "github.com/kubeovn/kube-ovn/pkg/client/clientset/versioned/fake"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/request"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

func TestHandleAddAddressAllocation(t *testing.T) {
	for _, tc := range []struct {
		name, ip, cidr, mac, wantError string
		allocated, waits               bool
	}{
		{name: "static IP waits for allocation", ip: "192.0.2.2", waits: true, wantError: "no address allocated"},
		{name: "allocated IP without CIDR", ip: "192.0.2.2", allocated: true, wantError: "invalid CIDR"},
		{name: "invalid annotations after allocation", ip: "192.0.2.2", cidr: "192.0.2.0/24", mac: "invalid", allocated: true, waits: true, wantError: "invalid network annotations"},
		{name: "allocated without IPAM", allocated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
					Name: "pod", Namespace: "ns",
					Annotations: map[string]string{
						util.IPAddressAnnotation:  tc.ip,
						util.CidrAnnotation:       tc.cidr,
						util.MacAddressAnnotation: tc.mac,
					},
				}}
				if tc.allocated {
					pod.Annotations[util.AllocatedAnnotation] = "true"
				}

				indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
				require.NoError(t, indexer.Add(pod))
				const node = "node-a"
				client := kubeovnfake.NewSimpleClientset(&kubeovnv1.IP{
					ObjectMeta: metav1.ObjectMeta{Name: ovs.PodNameToPortName(pod.Name, pod.Namespace, util.OvnProvider)},
					Spec:       kubeovnv1.IPSpec{NodeName: node},
				})
				handler := createCniServerHandler(&Configuration{NodeName: node, KubeOvnClient: client}, &Controller{
					podsLister: listerv1.NewPodLister(indexer),
				})
				body, err := json.Marshal(request.CniRequest{
					CniType: util.CniTypeName, PodName: pod.Name, PodNamespace: pod.Namespace,
					Provider: util.OvnProvider, IfName: "net1",
				})
				require.NoError(t, err)
				req := httptest.NewRequest(http.MethodPost, "/api/v1/add", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				start := time.Now()
				require.NotPanics(t, func() { createHandler(handler).ServeHTTP(response, req) })
				if tc.waits {
					require.GreaterOrEqual(t, time.Since(start), time.Second)
				}
				if tc.wantError == "" {
					require.Equal(t, http.StatusOK, response.Code, response.Body.String())
				} else {
					require.Equal(t, http.StatusInternalServerError, response.Code, response.Body.String())
					require.Contains(t, response.Body.String(), tc.wantError)
				}
				require.Empty(t, client.Actions())
			})
		})
	}
}
