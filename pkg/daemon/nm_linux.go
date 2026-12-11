package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/kubeovn/dbus/v5"
	"github.com/kubeovn/gonetworkmanager/v3"
	"github.com/vishvananda/netlink"
	"golang.org/x/exp/collection/set"
	"golang.org/x/mod/semver"
	"k8s.io/client-go/util/workqueue"
	"k8s.io/klog/v2"

	"github.com/kubeovn/kube-ovn/pkg/nmhelper"
)

const (
	nmIP4ConfigInterfacePropertiesChanged = gonetworkmanager.IP4ConfigInterface + ".PropertiesChanged"
	nmIP6ConfigInterfacePropertiesChanged = gonetworkmanager.IP6ConfigInterface + ".PropertiesChanged"

	nmDBusObjectPathIPConfig4 = gonetworkmanager.NetworkManagerObjectPath + "/IP4Config/"
	nmDBusObjectPathIPConfig6 = gonetworkmanager.NetworkManagerObjectPath + "/IP6Config/"
)

// errNetworkManagerUnavailable means that the helper is enabled but cni-server
// has not reached NetworkManager yet.
var errNetworkManagerUnavailable = errors.New("the NetworkManager helper is enabled, but cni-server cannot use NetworkManager on this node")

type networkManagerSyncer struct {
	enabled bool
	// connectLock serializes connect and the reset that follows a closed system
	// bus. Read manager only under it, or use the one connect returns.
	connectLock sync.Mutex
	manager     gonetworkmanager.NetworkManager
	workqueue   workqueue.TypedInterface[string]
	devices     set.Set[string]
	bridgeMap   map[string]string
	lock        sync.Mutex

	// reconnectMin and reconnectMax bound the backoff between the attempts to
	// connect again after the system bus closed. done stops those attempts.
	reconnectMin time.Duration
	reconnectMax time.Duration
	done         chan struct{}
}

// newNetworkManagerSyncer returns a syncer that does nothing unless the
// NetworkManager helper is enabled, so that with the switch off cni-server makes
// no D-Bus, NetworkManager or netlink calls for NetworkManager.
func newNetworkManagerSyncer(enableHelper bool) *networkManagerSyncer {
	if !enableHelper {
		return &networkManagerSyncer{}
	}
	return &networkManagerSyncer{
		enabled:   true,
		workqueue: workqueue.NewTypedWithConfig(workqueue.TypedQueueConfig[string]{Name: "NetworkManagerSyncer"}),
		devices:   set.Of[string](),
		bridgeMap: make(map[string]string),

		reconnectMin: time.Second,
		reconnectMax: 30 * time.Second,
		done:         make(chan struct{}),
	}
}

// connect connects to NetworkManager unless it already has. SetManaged calls it
// every time until it works, because NetworkManager may start after cni-server,
// and again after the system bus closes and watch gives the connection up.
func (n *networkManagerSyncer) connect() (gonetworkmanager.NetworkManager, error) {
	n.connectLock.Lock()
	defer n.connectLock.Unlock()
	if n.manager != nil {
		return n.manager, nil
	}
	manager, err := connectNetworkManager()
	if err != nil {
		return nil, fmt.Errorf("%w: %w; start NetworkManager or disable the helper", errNetworkManagerUnavailable, err)
	}
	n.manager = manager
	n.watch(manager)
	return manager, nil
}

// disconnect forgets manager after its signal channel closed, so that the next
// connect builds a new connection and a new watch.
func (n *networkManagerSyncer) disconnect(manager gonetworkmanager.NetworkManager) {
	n.connectLock.Lock()
	defer n.connectLock.Unlock()
	if n.manager == manager {
		n.manager = nil
	}
}

// reconnect connects to NetworkManager again after the system bus closed, with
// an exponential backoff, so that the watch comes back once the bus and
// NetworkManager do, even if no ProviderNetwork setup calls SetManaged. It
// stops once a connection (its own or one made by SetManaged) is up.
func (n *networkManagerSyncer) reconnect() {
	delay := n.reconnectMin
	for {
		select {
		case <-n.done:
			return
		case <-time.After(delay):
		}
		_, err := n.connect()
		if err == nil {
			klog.Info("connected to NetworkManager again; watching IP configuration changes")
			return
		}
		delay = min(2*delay, n.reconnectMax)
		klog.V(3).Infof("connecting to NetworkManager again failed, retrying in %v: %v", delay, err)
	}
}

func connectNetworkManager() (gonetworkmanager.NetworkManager, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	if _, err := dbus.SystemBus(dbus.WithContext(ctx)); err != nil {
		return nil, fmt.Errorf("failed to connect to system bus: %w", err)
	}

	// wait for the connection to be closed, so we can create NetworkManager client again
	<-ctx.Done()

	manager, err := gonetworkmanager.NewNetworkManager()
	if err != nil {
		return nil, fmt.Errorf("failed to connect to NetworkManager: %w", err)
	}

	running, err := manager.Running()
	if err != nil {
		return nil, fmt.Errorf("failed to check NetworkManager running state: %w", err)
	}
	if !running {
		return nil, errors.New("NetworkManager is not running")
	}
	return manager, nil
}

func (n *networkManagerSyncer) Run(handler func(nic, bridge string, delNonExistent bool) (int, error)) {
	if !n.enabled {
		return
	}

	go func() {
		for n.ProcessNextItem(handler) {
		}
	}()

	if _, err := n.connect(); err != nil {
		klog.Warningf("%v; ProviderNetwork setup on this node retries the connection", err)
	}
}

// watch queues the devices whose IP configuration NetworkManager changes.
func (n *networkManagerSyncer) watch(manager gonetworkmanager.NetworkManager) {
	go func() {
		ch := manager.Subscribe()
		defer manager.Unsubscribe()

		for {
			event, ok := <-ch
			if !ok {
				// The system bus connection dropped and closed the channel.
				klog.Warning("the system bus closed the NetworkManager signal channel; connecting to NetworkManager again")
				n.disconnect(manager)
				go n.reconnect()
				return
			}
			if event.Name != nmIP4ConfigInterfacePropertiesChanged &&
				event.Name != nmIP6ConfigInterfacePropertiesChanged {
				continue
			}
			path := string(event.Path)
			if !strings.HasPrefix(path, nmDBusObjectPathIPConfig4) &&
				!strings.HasPrefix(path, nmDBusObjectPathIPConfig6) {
				continue
			}

			devices, err := manager.GetDevices()
			if err != nil {
				klog.Errorf("failed to get NetworkManager devices: %v", err)
				continue
			}

			var device gonetworkmanager.Device
			for _, dev := range devices {
				if event.Name == nmIP4ConfigInterfacePropertiesChanged {
					config, err := dev.GetPropertyIP4Config()
					if err != nil {
						klog.Errorf("failed to get ipv4 config of device %s: %v", dev.GetPath(), err)
						break
					}
					if config != nil && config.GetPath() == event.Path {
						device = dev
						break
					}
				} else {
					config, err := dev.GetPropertyIP6Config()
					if err != nil {
						klog.Errorf("failed to get ipv6 config of device %s: %v", dev.GetPath(), err)
						break
					}
					if config != nil && config.GetPath() == event.Path {
						device = dev
						break
					}
				}
			}
			if device == nil {
				continue
			}

			name, err := device.GetPropertyIpInterface()
			if err != nil {
				klog.Errorf("failed to get IP interface of device %s: %v", device.GetPath(), err)
				continue
			}

			n.lock.Lock()
			if !n.devices.Contains(name) {
				n.lock.Unlock()
				continue
			}
			n.lock.Unlock()

			klog.Infof("ip address change detected on device %q, adding to workqueue", name)
			n.workqueue.Add(name)
		}
	}()
}

func (n *networkManagerSyncer) ProcessNextItem(handler func(nic, bridge string, delNonExistent bool) (int, error)) bool {
	nic, shutdown := n.workqueue.Get()
	if shutdown {
		return false
	}
	defer n.workqueue.Done(nic)

	klog.Infof("process device %v", nic)

	var bridge string
	n.lock.Lock()
	if !n.devices.Contains(nic) {
		n.lock.Unlock()
		return true
	}
	bridge = n.bridgeMap[nic]
	n.lock.Unlock()

	if _, err := handler(nic, bridge, true); err != nil {
		klog.Errorf("failed to handle NetworkManager event for device %s with bridge %s: %v", nic, bridge, err)
	}

	return true
}

func (n *networkManagerSyncer) AddDevice(nicName, bridge string) error {
	if !n.enabled {
		return nil
	}

	n.lock.Lock()
	klog.V(3).Infof("adding device %s with bridge %s", nicName, bridge)
	n.devices.Insert(nicName)
	n.bridgeMap[nicName] = bridge
	n.lock.Unlock()

	return nil
}

func (n *networkManagerSyncer) RemoveDevice(nicName string) {
	if !n.enabled {
		return
	}

	n.lock.Lock()
	n.devices.Delete(nicName)
	delete(n.bridgeMap, nicName)
	n.lock.Unlock()
}

func (n *networkManagerSyncer) SetManaged(name string, managed bool) error {
	if !n.enabled {
		return nil
	}
	manager, err := n.connect()
	if err != nil {
		return err
	}

	link, err := netlink.LinkByName(name)
	if err != nil {
		klog.Errorf("failed to get link %q: %v", name, err)
		return err
	}

	device, err := manager.GetDeviceByIpIface(name)
	if err != nil {
		klog.Errorf("failed to get device by IP iface %q: %v", name, err)
		return err
	}
	current, err := device.GetPropertyManaged()
	if err != nil {
		klog.Errorf("failed to get device property managed: %v", err)
		return err
	}
	if current == managed {
		return nil
	}

	if !managed {
		links, err := netlink.LinkList()
		if err != nil {
			klog.Errorf("failed to list network links: %v", err)
			return err
		}

		for _, l := range links {
			if l.Attrs().ParentIndex != link.Attrs().Index || l.Type() != "vlan" {
				continue
			}

			d, err := manager.GetDeviceByIpIface(l.Attrs().Name)
			if err != nil {
				klog.Errorf("failed to get device by IP iface %q: %v", l.Attrs().Name, err)
				return err
			}
			vlanManaged, err := d.GetPropertyManaged()
			if err != nil {
				klog.Errorf("failed to get property managed of device %s: %v", l.Attrs().Name, err)
				continue
			}
			if vlanManaged {
				// After setting device managed=no, the vlan interface will be set down by NetworkManager.
				klog.Infof(`device %q has a vlan interface %q managed by NetworkManager, will not set the NetworkManager property "managed" to %v`, name, l.Attrs().Name, managed)
				return nil
			}
		}

		version, err := manager.GetPropertyVersion()
		if err != nil {
			klog.Errorf("failed to get NetworkManager version: %v", err)
			return err
		}

		if !strings.HasPrefix(version, "v") {
			version = "v" + version
		}

		// Retrieving DNS configuration requires NetworkManager >= v1.6.0.
		// Do not set device managed=no if the version is < v1.6.0.
		if semver.Compare(version, "v1.6.0") < 0 {
			klog.Infof("NetworkManager version %s is less than v1.6.0", version)
			return nil
		}

		// requires NetworkManager >= v1.6
		dnsManager, err := gonetworkmanager.NewDnsManager()
		if err != nil {
			klog.Errorf("failed to initialize NetworkManager DNS manager: %v", err)
			return err
		}

		configurations, err := dnsManager.GetPropertyConfiguration()
		if err != nil {
			klog.Errorf("failed to get NetworkManager DNS configuration: %v", err)
			return err
		}

		for _, c := range configurations {
			if c.Interface == name {
				if len(c.Nameservers) != 0 {
					// After setting device managed=no on CentOS 7 with NetworkManager v1.18.x,
					// the DNS servers in /etc/resolv.conf configured on the device will be removed.
					// We don't want to change the host DNS configuration, so skip this operation.
					klog.Infof("DNS servers %s are configured on interface %s", strings.Join(c.Nameservers, ","), name)
					if semver.MajorMinor(version) == "v1.18" {
						klog.Infof("NetworkManager's version is v1.18.x")
						return nil
					}
				}
				break
			}
		}
	}

	deviceType, err := device.GetPropertyDeviceType()
	if err != nil {
		klog.Errorf("get device %s property device-type failed: %v", name, err)
		return err
	}

	if deviceType != gonetworkmanager.NmDeviceTypeTeam {
		klog.Infof(`setting device %s NetworkManager property "managed" to %v`, name, managed)
		if managed {
			err = device.SetPropertyManaged(true)
		} else {
			err = setUnmanaged(nmhelper.Socket, name)
		}
		if err != nil {
			klog.Errorf("failed to set device property managed to %v: %v", managed, err)
			return err
		}
	} else {
		klog.Infof("device %s is a team interface, not setting NetworkManager property \"unmanaged\"", name)
	}

	return nil
}

// setUnmanaged asks the nm-helper container to set a device unmanaged; it is
// the only such write, cni-server never does it itself.
func setUnmanaged(socket, name string) error {
	if err := nmhelper.SetUnmanaged(socket, name); err != nil {
		return fmt.Errorf("failed to set %s unmanaged: %w", name, err)
	}
	return nil
}
