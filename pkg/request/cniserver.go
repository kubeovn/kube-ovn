package request

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/containernetworking/cni/pkg/types"
	"github.com/parnurzeal/gorequest"
)

// CniServerClient is the client to visit cniserver
type CniServerClient struct {
	*gorequest.SuperAgent
	httpClient *http.Client
}

var (
	ErrPodDeleted           = errors.New("pod was deleted or is terminating")
	ErrCNIInterfaceRemoved  = errors.New("CNI interface was removed from OVN")
	ErrLifecycleUnsupported = errors.New("CNI daemon does not support lifecycle watchers")
)

// PodWatchRequest identifies a Pod whose lifecycle must remain valid while a
// prepared CNI plan is being executed.
type PodWatchRequest struct {
	PodName      string `json:"pod_name"`
	PodNamespace string `json:"pod_namespace"`
	PodUID       string `json:"pod_uid,omitempty"`
}

type InterfaceWatchRequest struct {
	InterfaceName string `json:"interface_name"`
	ContainerID   string `json:"container_id,omitempty"`
	InterfaceUUID string `json:"interface_uuid,omitempty"`
}

// Route represents a requested route
type Route struct {
	Destination string `json:"dst,omitempty"`
	Gateway     string `json:"gw,omitempty"`
}

// IPConfig represents a single IP configuration (one per protocol)
type IPConfig struct {
	Protocol string `json:"protocol"`
	IP       string `json:"ip"`
	CIDR     string `json:"cidr"`
	Gateway  string `json:"gateway,omitempty"`
}

// CniRequest is the cniserver request format
type CniRequest struct {
	CniType      string    `json:"cni_type"`
	PodName      string    `json:"pod_name"`
	PodNamespace string    `json:"pod_namespace"`
	PodUID       string    `json:"pod_uid,omitempty"`
	ContainerID  string    `json:"container_id"`
	NetNs        string    `json:"net_ns"`
	IfName       string    `json:"if_name"`
	Provider     string    `json:"provider"`
	Routes       []Route   `json:"routes"`
	DNS          types.DNS `json:"dns"`
	VfDriver     string    `json:"vf_driver"`
	// PciAddrs in case of using sriov
	DeviceID string `json:"deviceID"`
	// dpdk
	// empty dir volume for sharing vhost user unix socket
	VhostUserSocketVolumeName  string              `json:"vhost_user_socket_volume_name"`
	VhostUserSocketName        string              `json:"vhost_user_socket_name"`
	VhostUserSocketConsumption string              `json:"vhost_user_socket_consumption"`
	PrepareOnly                bool                `json:"prepare_only,omitempty"`
	Plan                       *CNIPlan            `json:"plan,omitempty"`
	Execution                  *CNIExecutionResult `json:"execution,omitempty"`
}

// CNIPlan contains the validated inputs needed by the privileged CNI executor.
// It deliberately contains network intent rather than shell commands or paths.
type CNIPlan struct {
	CniType                    string    `json:"cni_type"`
	PodName                    string    `json:"pod_name"`
	PodNamespace               string    `json:"pod_namespace"`
	PodUID                     string    `json:"pod_uid,omitempty"`
	ContainerID                string    `json:"container_id"`
	NetNs                      string    `json:"net_ns"`
	IfName                     string    `json:"if_name"`
	Provider                   string    `json:"provider"`
	Routes                     []Route   `json:"routes,omitempty"`
	DNS                        types.DNS `json:"dns"`
	VfDriver                   string    `json:"vf_driver,omitempty"`
	DeviceID                   string    `json:"device_id,omitempty"`
	VhostUserSocketVolumeName  string    `json:"vhost_user_socket_volume_name,omitempty"`
	VhostUserSocketName        string    `json:"vhost_user_socket_name,omitempty"`
	VhostUserSocketConsumption string    `json:"vhost_user_socket_consumption,omitempty"`
	ShortSharedDir             string    `json:"short_shared_dir,omitempty"`
	OriginSharedDir            string    `json:"origin_shared_dir,omitempty"`
	MacAddress                 string    `json:"mac_address,omitempty"`
	IP                         string    `json:"ip,omitempty"`
	IPAddr                     string    `json:"ip_addr,omitempty"`
	CIDR                       string    `json:"cidr,omitempty"`
	Gateway                    string    `json:"gateway,omitempty"`
	MTU                        int       `json:"mtu,omitempty"`
	IsDefaultRoute             bool      `json:"is_default_route,omitempty"`
	VMMigration                bool      `json:"vm_migration,omitempty"`
	RoutedSubnet               bool      `json:"routed_subnet,omitempty"`
	IPAMOnly                   bool      `json:"ipam_only,omitempty"`
	GatewayCheckMode           int       `json:"gateway_check_mode,omitempty"`
	U2OInterconnectionIP       string    `json:"u2o_interconnection_ip,omitempty"`
	OldPodName                 string    `json:"old_pod_name,omitempty"`
	EncapIP                    string    `json:"encap_ip,omitempty"`
	LocalnetSubnet             string    `json:"localnet_subnet,omitempty"`
	AppendIfName               bool      `json:"append_if_name,omitempty"`
	Ingress                    string    `json:"ingress,omitempty"`
	Egress                     string    `json:"egress,omitempty"`
	IngressBurst               string    `json:"ingress_burst,omitempty"`
	EgressBurst                string    `json:"egress_burst,omitempty"`
	Latency                    string    `json:"latency,omitempty"`
	Limit                      string    `json:"limit,omitempty"`
	Loss                       string    `json:"loss,omitempty"`
	Jitter                     string    `json:"jitter,omitempty"`
	NicType                    string    `json:"nic_type,omitempty"`
	Subnet                     string    `json:"subnet,omitempty"`
	MirrorEnabled              bool      `json:"mirror_enabled,omitempty"`
	MirrorControl              string    `json:"mirror_control,omitempty"`
	Delete                     bool      `json:"delete,omitempty"`
	EnableArpDetectIPConflict  bool      `json:"enable_arp_detect_ip_conflict,omitempty"`
}

// CNIExecutionResult reports facts observed after privileged execution.
type CNIExecutionResult struct {
	Routes                []Route `json:"routes,omitempty"`
	HostNicName           string  `json:"host_nic_name,omitempty"`
	ContainerNicName      string  `json:"container_nic_name,omitempty"`
	ShortSharedDirCreated bool    `json:"short_shared_dir_created,omitempty"`
	InterfaceUUID         string  `json:"interface_uuid,omitempty"`
}

// CniResponse is the cniserver response format
type CniResponse struct {
	IPs        []IPConfig `json:"ips"`
	MacAddress string     `json:"mac_address"`
	Routes     []Route    `json:"routes"`
	Mtu        int        `json:"mtu"`
	PodNicName string     `json:"nicname"`
	DNS        types.DNS  `json:"dns"`
	Err        string     `json:"error"`
	Plan       *CNIPlan   `json:"plan,omitempty"`
}

// Add pod request
func (csc CniServerClient) Add(podRequest CniRequest) (*CniResponse, error) {
	resp := CniResponse{}
	res, _, errors := csc.Post("http://dummy/api/v1/add").Send(podRequest).EndStruct(&resp)
	if len(errors) != 0 {
		return nil, errors[0]
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("request ip return %d %s", res.StatusCode, resp.Err)
	}
	return &resp, nil
}

// Del pod request
func (csc CniServerClient) Del(podRequest CniRequest) error {
	res, body, errors := csc.Post("http://dummy/api/v1/del").Send(podRequest).End()
	if len(errors) != 0 {
		return errors[0]
	}
	if res.StatusCode != http.StatusNoContent {
		return fmt.Errorf("delete ip return %d %s", res.StatusCode, body)
	}
	return nil
}

// PrepareDelete obtains a deletion plan without changing host networking.
func (csc CniServerClient) PrepareDelete(podRequest CniRequest) (*CniResponse, error) {
	response := CniResponse{}
	res, _, errors := csc.Post("http://dummy/api/v1/del").Send(podRequest).EndStruct(&response)
	if len(errors) != 0 {
		return nil, errors[0]
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("prepare delete return %d %s", res.StatusCode, response.Err)
	}
	return &response, nil
}

// Commit reports successful local execution after a prepare-only request.
func (csc CniServerClient) Commit(podRequest CniRequest) error {
	res, body, errors := csc.Post("http://dummy/api/v1/commit").Send(podRequest).End()
	if len(errors) != 0 {
		return errors[0]
	}
	if res.StatusCode != http.StatusNoContent {
		return fmt.Errorf("commit ip return %d %s", res.StatusCode, body)
	}
	return nil
}

// WatchPod blocks until the daemon observes the Pod being deleted or the
// supplied context is canceled. It uses a regular HTTP client so cancellation
// closes the Unix-socket request immediately.
func (csc CniServerClient) WatchPod(ctx context.Context, podName, podNamespace string) error {
	return csc.WatchPodWithUID(ctx, podName, podNamespace, "")
}

// WatchPodWithUID additionally binds the watch to the prepared Pod so a stale
// informer event for an earlier same-name Pod cannot cancel a replacement.
func (csc CniServerClient) WatchPodWithUID(ctx context.Context, podName, podNamespace, podUID string) error {
	body, err := json.Marshal(PodWatchRequest{PodName: podName, PodNamespace: podNamespace, PodUID: podUID})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://dummy/api/v1/watch", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := csc.httpClient
	if client == nil {
		return errors.New("CNI server client has no HTTP transport")
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusGone {
		return fmt.Errorf("watch Pod %s/%s: %w", podNamespace, podName, ErrPodDeleted)
	}
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("watch Pod %s/%s returned status %d", podNamespace, podName, resp.StatusCode)
	}
	return nil
}

// WatchInterface blocks until the daemon observes the OVS interface losing
// ovn-installed or disappearing from OVSDB.
func (csc CniServerClient) WatchInterface(ctx context.Context, interfaceName string) error {
	return csc.WatchInterfaceForContainer(ctx, interfaceName, "")
}

func (csc CniServerClient) WatchInterfaceForContainer(ctx context.Context, interfaceName, containerID string) error {
	return csc.WatchInterfaceForExecution(ctx, interfaceName, containerID, "")
}

func (csc CniServerClient) WatchInterfaceForExecution(ctx context.Context, interfaceName, containerID, interfaceUUID string) error {
	body, err := json.Marshal(InterfaceWatchRequest{InterfaceName: interfaceName, ContainerID: containerID, InterfaceUUID: interfaceUUID})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://dummy/api/v1/watch-interface", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := csc.httpClient
	if client == nil {
		return errors.New("CNI server client has no HTTP transport")
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusGone {
		return fmt.Errorf("watch OVS interface %s: %w", interfaceName, ErrCNIInterfaceRemoved)
	}
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("watch OVS interface %s returned status %d", interfaceName, resp.StatusCode)
	}
	return nil
}

// WaitInterfaceInstalled blocks until the daemon observes ovn-installed on the
// OVS interface in its monitored cache.
func (csc CniServerClient) WaitInterfaceInstalled(ctx context.Context, interfaceName string) error {
	return csc.WaitInterfaceInstalledForContainer(ctx, interfaceName, "")
}

func (csc CniServerClient) WaitInterfaceInstalledForContainer(ctx context.Context, interfaceName, containerID string) error {
	return csc.WaitInterfaceInstalledForExecution(ctx, interfaceName, containerID, "")
}

func (csc CniServerClient) WaitInterfaceInstalledForExecution(ctx context.Context, interfaceName, containerID, interfaceUUID string) error {
	body, err := json.Marshal(InterfaceWatchRequest{InterfaceName: interfaceName, ContainerID: containerID, InterfaceUUID: interfaceUUID})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://dummy/api/v1/wait-interface-installed", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := csc.httpClient
	if client == nil {
		return errors.New("CNI server client has no HTTP transport")
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusGone {
		return fmt.Errorf("wait for OVS interface %s to be installed: %w", interfaceName, ErrCNIInterfaceRemoved)
	}
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("wait for OVS interface %s to be installed returned status %d", interfaceName, resp.StatusCode)
	}
	return nil
}

// Health verifies that the daemon is still servicing requests on the CNI
// socket. It is intentionally separate from WatchPod because a live HTTP
// connection does not prove that the daemon is making progress.
func (csc CniServerClient) Health(ctx context.Context) error {
	client := csc.httpClient
	if client == nil {
		return errors.New("CNI server client has no HTTP transport")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://dummy/api/v1/health", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return ErrLifecycleUnsupported
	}
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("CNI daemon health check returned status %d", resp.StatusCode)
	}
	return nil
}
