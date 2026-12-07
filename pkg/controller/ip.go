package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"reflect"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ipam"
	"github.com/kubeovn/kube-ovn/pkg/ovs"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

const (
	reasonAddIPFailed    = "AddIPFailed"
	reasonUpdateIPFailed = "UpdateIPFailed"
)

func (c *Controller) recordIPError(ip *kubeovnv1.IP, reason string, err error) {
	if strings.HasPrefix(ip.Name, util.U2OInterconnName[:20]) ||
		strings.HasPrefix(ip.Name, util.McastQuerierName[:14]) {
		return
	}
	if c.recorder != nil {
		c.recorder.Eventf(ip, corev1.EventTypeWarning, reason, "%s", err.Error())
	}
}

func (c *Controller) enqueueAddIP(obj any) {
	ipObj := obj.(*kubeovnv1.IP)
	if strings.HasPrefix(ipObj.Name, util.U2OInterconnName[0:20]) ||
		strings.HasPrefix(ipObj.Name, util.McastQuerierName[0:14]) {
		return
	}
	klog.V(3).Infof("enqueue update status subnet %s", ipObj.Spec.Subnet)
	c.enqueueSubnetStatus(ipObj.Spec.Subnet, "IP")

	key := cache.MetaObjectToName(ipObj).String()
	klog.V(3).Infof("enqueue add ip %s", key)
	c.addIPQueue.Add(key)
}

func (c *Controller) enqueueUpdateIP(oldObj, newObj any) {
	oldIP := oldObj.(*kubeovnv1.IP)
	newIP := newObj.(*kubeovnv1.IP)
	// The update is already stored when this handler runs, so a change of these specs
	// can only be reported. The handler then returns without enqueuing the ip.
	if oldIP.Spec.Subnet != "" && newIP.Spec.Subnet != oldIP.Spec.Subnet {
		err := fmt.Errorf("ip %s subnet changed from %s to %s", newIP.Name, oldIP.Spec.Subnet, newIP.Spec.Subnet)
		klog.Warning(err)
		c.recordIPError(newIP, reasonUpdateIPFailed, err)
		c.enqueueSubnetStatus(oldIP.Spec.Subnet, "IP")
		c.enqueueSubnetStatus(newIP.Spec.Subnet, "IP")
		return
	}
	if oldIP.Spec.Namespace != "" && newIP.Spec.Namespace != oldIP.Spec.Namespace {
		err := fmt.Errorf("ip %s namespace changed from %s to %s", newIP.Name, oldIP.Spec.Namespace, newIP.Spec.Namespace)
		klog.Warning(err)
		c.recordIPError(newIP, reasonUpdateIPFailed, err)
		return
	}
	if oldIP.Spec.PodName != "" && newIP.Spec.PodName != oldIP.Spec.PodName {
		err := fmt.Errorf("ip %s podName changed from %s to %s", newIP.Name, oldIP.Spec.PodName, newIP.Spec.PodName)
		klog.Warning(err)
		c.recordIPError(newIP, reasonUpdateIPFailed, err)
		return
	}
	if oldIP.Spec.PodType != "" && newIP.Spec.PodType != oldIP.Spec.PodType {
		err := fmt.Errorf("ip %s podType changed from %s to %s", newIP.Name, oldIP.Spec.PodType, newIP.Spec.PodType)
		klog.Warning(err)
		c.recordIPError(newIP, reasonUpdateIPFailed, err)
		return
	}
	if oldIP.Spec.MacAddress != "" && newIP.Spec.MacAddress != oldIP.Spec.MacAddress {
		err := fmt.Errorf("ip %s macAddress changed from %s to %s", newIP.Name, oldIP.Spec.MacAddress, newIP.Spec.MacAddress)
		klog.Warning(err)
		c.recordIPError(newIP, reasonUpdateIPFailed, err)
		return
	}
	if oldIP.Spec.V4IPAddress != "" && newIP.Spec.V4IPAddress != oldIP.Spec.V4IPAddress {
		err := fmt.Errorf("ip %s v4IPAddress changed from %s to %s", newIP.Name, oldIP.Spec.V4IPAddress, newIP.Spec.V4IPAddress)
		klog.Warning(err)
		c.recordIPError(newIP, reasonUpdateIPFailed, err)
		return
	}
	if oldIP.Spec.V6IPAddress != "" {
		// v6 ip address can not use upper case
		if util.ContainsUppercase(newIP.Spec.V6IPAddress) {
			err := fmt.Errorf("ip %s v6 ip address %s can not contain upper case", newIP.Name, newIP.Spec.V6IPAddress)
			klog.Error(err)
			if newIP.Spec.V6IPAddress != oldIP.Spec.V6IPAddress {
				c.recordIPError(newIP, reasonUpdateIPFailed, err)
			}
			return
		}
		if newIP.Spec.V6IPAddress != oldIP.Spec.V6IPAddress {
			err := fmt.Errorf("ip %s v6IPAddress changed from %s to %s", newIP.Name, oldIP.Spec.V6IPAddress, newIP.Spec.V6IPAddress)
			klog.Warning(err)
			c.recordIPError(newIP, reasonUpdateIPFailed, err)
			return
		}
	}
	if !newIP.DeletionTimestamp.IsZero() {
		key := cache.MetaObjectToName(newIP).String()
		klog.V(3).Infof("enqueue update ip %s", key)
		c.updateIPQueue.Add(key)
		return
	}
}

func (c *Controller) enqueueDelIP(obj any) {
	var ipObj *kubeovnv1.IP
	switch t := obj.(type) {
	case *kubeovnv1.IP:
		ipObj = t
	case cache.DeletedFinalStateUnknown:
		ip, ok := t.Obj.(*kubeovnv1.IP)
		if !ok {
			klog.Warningf("unexpected object type: %T", t.Obj)
			return
		}
		ipObj = ip
	default:
		klog.Warningf("unexpected type: %T", obj)
		return
	}

	if strings.HasPrefix(ipObj.Name, util.McastQuerierName[0:14]) {
		// Recheck deletion only after the informer has removed the querier IP
		// from its cache, so stale usage cannot keep the subnet finalizer.
		c.enqueueSubnetReconcile(ipObj.Spec.Subnet)
		return
	}
	if strings.HasPrefix(ipObj.Name, util.U2OInterconnName[0:20]) {
		return
	}

	key := cache.MetaObjectToName(ipObj).String()
	klog.V(3).Infof("enqueue del ip %s", key)
	c.delIPQueue.Add(ipObj)
}

func (c *Controller) handleAddReservedIP(key string) (err error) {
	ip, err := c.ipsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	defer func() {
		if err != nil {
			c.recordIPError(ip, reasonAddIPFailed, err)
		}
	}()
	if !ip.DeletionTimestamp.IsZero() {
		klog.Infof("handle add process stop for deleting ip %s", ip.Name)
		return nil
	}
	if len(ip.Finalizers) != 0 {
		// finalizer already added, no need to handle it again
		return nil
	}

	klog.V(3).Infof("handle add reserved ip %s", ip.Name)

	if ip.Spec.Subnet == "" {
		err := errors.New("subnet parameter cannot be empty")
		klog.Error(err)
		return err
	}

	if ip.Spec.PodType != "" &&
		ip.Spec.PodType != util.KindVirtualMachine &&
		ip.Spec.PodType != util.KindStatefulSet {
		err := fmt.Errorf("podType %s is not supported", ip.Spec.PodType)
		klog.Error(err)
		return err
	}

	subnet, err := c.subnetsLister.Get(ip.Spec.Subnet)
	if err != nil {
		err = fmt.Errorf("failed to get subnet %s: %w", ip.Spec.Subnet, err)
		klog.Error(err)
		return err
	}

	portName := ovs.PodNameToPortName(ip.Spec.PodName, ip.Spec.Namespace, subnet.Spec.Provider)
	if portName != ip.Name {
		// invalid ip or node ip, no need to handle it here
		klog.V(3).Infof("port name %s is not equal to ip name %s", portName, ip.Name)
		return nil
	}

	// not handle add the ip, which created in pod process, lsp created before ip
	lsp, err := c.getLogicalSwitchPort(portName, true)
	if err != nil {
		klog.Errorf("failed to list logical switch ports %s, %v", portName, err)
		return err
	}
	if lsp != nil {
		// port already exists means the ip already created
		klog.V(3).Infof("ip %s is ready", portName)
		return nil
	}

	// v6 ip address can not use upper case
	if util.ContainsUppercase(ip.Spec.V6IPAddress) {
		err := fmt.Errorf("ip %s v6 ip address %s can not contain upper case", ip.Name, ip.Spec.V6IPAddress)
		klog.Error(err)
		return err
	}
	v4IP, v6IP, mac, err := c.ipAcquireAddress(ip, subnet)
	if err != nil {
		err = fmt.Errorf("failed to acquire ip address %w", err)
		klog.Error(err)
		return err
	}
	ipStr := util.GetStringIP(v4IP, v6IP)
	if err := c.createOrUpdateIPCR(ip.Name, ip.Spec.PodName, ipStr, mac, subnet.Name, ip.Spec.Namespace, ip.Spec.NodeName, ip.Spec.PodType); err != nil {
		err = fmt.Errorf("failed to create ips CR %s.%s: %w", ip.Spec.PodName, ip.Spec.Namespace, err)
		klog.Error(err)
		return err
	}

	ip = ip.DeepCopy()
	if ip.Labels == nil {
		ip.Labels = map[string]string{}
	}
	if ip.Labels[util.IPReservedLabel] != "false" {
		ip.Labels[util.IPReservedLabel] = "true"
		patchPayloadTemplate := `[{ "op": "%s", "path": "/metadata/labels", "value": %s }]`
		raw, err := json.Marshal(ip.Labels)
		if err != nil {
			klog.Error(err)
			return err
		}
		op := "replace"
		patchPayload := fmt.Sprintf(patchPayloadTemplate, op, raw)
		if _, err := c.config.KubeOvnClient.KubeovnV1().IPs().Patch(context.Background(), ip.Name,
			types.JSONPatchType, []byte(patchPayload), metav1.PatchOptions{}); err != nil {
			klog.Errorf("failed to patch label for ip %s, %v", ip.Name, err)
			return err
		}
	}
	return nil
}

func (c *Controller) handleUpdateIP(key string) (err error) {
	cachedIP, err := c.ipsLister.Get(key)
	if err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Error(err)
		return err
	}
	defer func() {
		if err != nil {
			c.recordIPError(cachedIP, reasonUpdateIPFailed, err)
		}
	}()
	if !cachedIP.DeletionTimestamp.IsZero() {
		klog.Infof("handle deleting ip %s", cachedIP.Name)
		subnet, err := c.subnetsLister.Get(cachedIP.Spec.Subnet)
		if err != nil {
			if !k8serrors.IsNotFound(err) {
				klog.Errorf("failed to get subnet %s: %v", cachedIP.Spec.Subnet, err)
				return err
			}
			// subnet not found, but ip exists, check if the ip is u2o ip or mcast querier ip
			// if yes, remove finalizer to let ip be deleted
			klog.Warningf("subnet %s not found for deleting ip %s", cachedIP.Spec.Subnet, cachedIP.Name)
			if strings.HasPrefix(cachedIP.Name, util.U2OInterconnName[0:20]) ||
				strings.HasPrefix(cachedIP.Name, util.McastQuerierName[0:14]) {
				if err = c.handleDelIPFinalizer(cachedIP); err != nil {
					klog.Errorf("failed to remove finalizer for deleting ip %s: %v", cachedIP.Name, err)
					return err
				}
				return nil
			}
		}
		portName := cachedIP.Name
		if isOvnSubnet(subnet) {
			port, err := c.getLogicalSwitchPort(portName, true)
			if err != nil {
				klog.Errorf("failed to get logical switch port %s: %v", portName, err)
				return err
			}
			if port != nil {
				klog.Infof("delete ip cr lsp %s from switch %s", portName, subnet.Name)
				if err := c.deleteLogicalSwitchPort(portName); err != nil {
					klog.Errorf("failed to delete ip cr lsp %s from switch %s: %v", portName, subnet.Name, err)
					return err
				}
				klog.V(3).Infof("sync sg for deleted port %s", portName)
				sgList, err := c.getPortSg(port)
				if err != nil {
					klog.Errorf("get port sg failed, %v", err)
					return err
				}
				for _, sgName := range sgList {
					if sgName != "" {
						c.syncSgPortsQueue.Add(sgName)
					}
				}
			}
		}
		podKey := fmt.Sprintf("%s/%s", cachedIP.Spec.Namespace, cachedIP.Spec.PodName)
		if cachedIP.Spec.Namespace == "" && portName == util.NodeLspName(cachedIP.Spec.NodeName) {
			// a node address is allocated under its port name, not a pod key: releasing it under
			// another key frees the address but leaves the node's entry behind with a nil address
			podKey = portName
		}
		klog.Infof("ip cr %s release ipam pod key %s from subnet %s", cachedIP.Name, podKey, cachedIP.Spec.Subnet)
		c.ipam.ReleaseAddressByNic(podKey, portName, cachedIP.Spec.Subnet)
		if err = c.handleDelIPFinalizer(cachedIP); err != nil {
			klog.Errorf("failed to handle del ip finalizer %v", err)
			return err
		}
		c.enqueueSubnetStatus(cachedIP.Spec.Subnet, "IP")
	}
	return nil
}

func (c *Controller) handleDelIP(ip *kubeovnv1.IP) error {
	klog.Infof("deleting ip %s enqueue update status subnet %s", ip.Name, ip.Spec.Subnet)
	c.enqueueSubnetStatus(ip.Spec.Subnet, "IP")
	return nil
}

func (c *Controller) syncIPFinalizer(cl client.Client) error {
	// migrate deprecated finalizer to new finalizer
	ips := &kubeovnv1.IPList{}
	return migrateFinalizers(cl, ips, func(i int) (client.Object, client.Object) {
		if i < 0 || i >= len(ips.Items) {
			return nil, nil
		}
		return ips.Items[i].DeepCopy(), ips.Items[i].DeepCopy()
	})
}

func (c *Controller) handleDelIPFinalizer(cachedIP *kubeovnv1.IP) error {
	if len(cachedIP.GetFinalizers()) == 0 {
		return nil
	}
	newIP := cachedIP.DeepCopy()
	controllerutil.RemoveFinalizer(newIP, util.DeprecatedFinalizerName)
	controllerutil.RemoveFinalizer(newIP, util.KubeOVNControllerFinalizer)
	patch, err := util.GenerateMergePatchPayload(cachedIP, newIP)
	if err != nil {
		klog.Errorf("failed to generate patch payload for ip %s, %v", cachedIP.Name, err)
		return err
	}
	if _, err := c.config.KubeOvnClient.KubeovnV1().IPs().Patch(context.Background(), cachedIP.Name,
		types.MergePatchType, patch, metav1.PatchOptions{}, ""); err != nil {
		if k8serrors.IsNotFound(err) {
			return nil
		}
		klog.Errorf("failed to remove finalizer from ip %s, %v", cachedIP.Name, err)
		return err
	}
	return nil
}

func (c *Controller) acquireIPAddress(subnetName, name, nicName string) (string, string, string, error) {
	return c.acquireIPAddressWithContext(context.Background(), nil, subnetName, name, nicName)
}

func (c *Controller) acquireIPAddressWithContext(ctx context.Context, subnet *kubeovnv1.Subnet, subnetName, name, nicName string) (string, string, string, error) {
	var skippedAddrs []string
	if subnet != nil && c.subnetRuntimeIPAMAddressWriter != nil {
		// Screen node addresses before publishing a durable allocation owner.
		nodes, err := c.subnetIPConflictNodes(subnet)
		if err != nil {
			return "", "", "", err
		}
		for _, node := range nodes {
			ipv4, ipv6 := util.GetNodeInternalIP(*node)
			if ipv4 != "" {
				skippedAddrs = append(skippedAddrs, ipv4)
			}
			if ipv6 != "" {
				skippedAddrs = append(skippedAddrs, ipv6)
			}
		}
	}
	checkConflict := true
	retriedRejectedAddress := false
	for {
		result, err := c.runSubnetRuntimeIPAMAddressMutation(ctx, subnet, SubnetRuntimeIPAMAddressRequest{
			Operation:     SubnetRuntimeIPAMAllocateAddressOperation,
			SubnetName:    subnetName,
			PodName:       name,
			NICName:       nicName,
			SkippedAddrs:  skippedAddrs,
			CheckConflict: checkConflict,
		}, func(_ context.Context) (SubnetRuntimeIPAMAddressResult, error) {
			v4, v6, mac, err := c.ipam.GetRandomAddress(name, nicName, nil, subnetName, "", skippedAddrs, checkConflict)
			return SubnetRuntimeIPAMAddressResult{V4: v4, V6: v6, MAC: mac}, err
		})
		if errors.Is(err, ipam.ErrConflict) && subnet != nil && c.subnetRuntimeIPAMAddressWriter != nil && !retriedRejectedAddress {
			released, releaseErr := c.releaseUnpublishedSubnetIP(ctx, subnet, name, nicName, skippedAddrs)
			if releaseErr != nil {
				return "", "", "", errors.Join(err, releaseErr)
			}
			if released {
				retriedRejectedAddress = true
				continue
			}
		}
		if err != nil {
			klog.Error(err)
			return "", "", "", err
		}
		v4ip, v6ip, mac := result.V4, result.V6, result.MAC

		ipv4OK, ipv6OK, err := c.validatePodIP(name, subnetName, v4ip, v6ip)
		if err != nil {
			klog.Error(err)
			return "", "", "", err
		}

		if ipv4OK && ipv6OK {
			return v4ip, v6ip, mac, nil
		}

		if !ipv4OK {
			skippedAddrs = append(skippedAddrs, v4ip)
		}
		if !ipv6OK {
			skippedAddrs = append(skippedAddrs, v6ip)
		}
	}
}

// releaseUnpublishedSubnetIP retires a rejected candidate only if it never
// reached the IP API. Published allocations retain their existing owner.
func (c *Controller) releaseUnpublishedSubnetIP(ctx context.Context, subnet *kubeovnv1.Subnet, name, nicName string, skippedAddrs []string) (bool, error) {
	if len(skippedAddrs) == 0 {
		return false, nil
	}
	ipv4, ipv6, mac, found := c.ipam.GetPodAddressByNic(name, nicName, subnet.Name)
	if !found || !slices.Contains(skippedAddrs, ipv4) && !slices.Contains(skippedAddrs, ipv6) {
		return false, nil
	}
	if _, err := c.config.KubeOvnClient.KubeovnV1().IPs().Get(ctx, name, metav1.GetOptions{}); !k8serrors.IsNotFound(err) {
		return false, err
	}
	_, err := c.subnetRuntimeIPAMAddressWriter(ctx, subnet, SubnetRuntimeIPAMAddressRequest{
		Operation: SubnetRuntimeIPAMReleaseAddressOperation, SubnetName: subnet.Name,
		PodName: name, NICName: nicName, ExpectedV4: ipv4, ExpectedV6: ipv6, ExpectedMAC: mac,
	})
	return err == nil, err
}

func (c *Controller) acquireStaticIPAddress(subnetName, name, nicName, ip string, macPointer *string) (string, string, string, error) {
	return c.acquireStaticIPAddressWithContext(context.Background(), nil, subnetName, name, nicName, ip, macPointer)
}

func (c *Controller) acquireStaticIPAddressWithContext(ctx context.Context, subnet *kubeovnv1.Subnet, subnetName, name, nicName, ip string, macPointer *string) (string, string, string, error) {
	checkConflict := true
	for ipStr := range strings.SplitSeq(ip, ",") {
		if net.ParseIP(ipStr) == nil {
			return "", "", "", fmt.Errorf("failed to parse vip ip %s", ipStr)
		}
	}

	result, err := c.runSubnetRuntimeIPAMAddressMutation(ctx, subnet, SubnetRuntimeIPAMAddressRequest{
		Operation:     SubnetRuntimeIPAMAllocateAddressOperation,
		SubnetName:    subnetName,
		PodName:       name,
		NICName:       nicName,
		RequestedIP:   ip,
		MAC:           macPointer,
		CheckConflict: checkConflict,
	}, func(_ context.Context) (SubnetRuntimeIPAMAddressResult, error) {
		v4, v6, mac, err := c.ipam.GetStaticAddress(name, nicName, ip, macPointer, subnetName, checkConflict)
		return SubnetRuntimeIPAMAddressResult{V4: v4, V6: v6, MAC: mac}, err
	})
	if err != nil {
		klog.Errorf("failed to get static virtual ip '%s', subnet '%s', %v", ip, subnetName, err)
		return "", "", "", err
	}
	return result.V4, result.V6, result.MAC, nil
}

func (c *Controller) createOrUpdateIPCR(ipCRName, podName, ip, mac, subnetName, ns, nodeName, podType string) error {
	return c.createOrUpdateIPCRWithContext(context.Background(), ipCRName, podName, ip, mac, subnetName, ns, nodeName, podType)
}

func (c *Controller) createOrUpdateIPCRWithContext(ctx context.Context, ipCRName, podName, ip, mac, subnetName, ns, nodeName, podType string) error {
	if err := c.checkSubnetRuntimeFence(ctx); err != nil {
		return err
	}
	// `ipCRName`: pod or vm IP name must set ip CR name when creating ip CR
	var key, ipName string
	var owner *metav1.OwnerReference
	if ipCRName != "" {
		// pod IP
		key = podName
		ipName = ipCRName
	} else {
		// node IP, u2o IP or mcast querier IP
		switch {
		case subnetName == c.config.NodeSwitch:
			node, err := c.nodesLister.Get(nodeName)
			if err != nil {
				err = fmt.Errorf("failed to get node %s: %w", nodeName, err)
				klog.Error(err)
				return err
			}
			key = nodeName
			ipName = util.NodeLspName(nodeName)
			owner = &metav1.OwnerReference{
				APIVersion: corev1.SchemeGroupVersion.String(),
				Kind:       util.KindNode,
				Name:       nodeName,
				UID:        node.UID,
			}
		case strings.HasPrefix(podName, util.U2OInterconnName[0:20]) || strings.HasPrefix(podName, util.McastQuerierName[0:14]):
			// u2o IP or mcast querier IP
			subnet, err := c.subnetsLister.Get(subnetName)
			if err != nil {
				err = fmt.Errorf("failed to get subnet %s: %w", subnetName, err)
				klog.Error(err)
				return err
			}
			key = podName
			ipName = podName
			owner = &metav1.OwnerReference{
				APIVersion: kubeovnv1.SchemeGroupVersion.String(),
				Kind:       util.KindSubnet,
				Name:       subnetName,
				UID:        subnet.UID,
			}
		}
	}

	var err error
	var ipCR *kubeovnv1.IP
	ipCR, err = c.ipsLister.Get(ipName)
	if err != nil {
		if !k8serrors.IsNotFound(err) {
			err := fmt.Errorf("failed to get ip CR %s: %w", ipName, err)
			klog.Error(err)
			return err
		}
		// the returned pointer is not nil if the CR does not exist
		ipCR = nil
	}
	if ipCR != nil && !ipCR.DeletionTimestamp.IsZero() {
		// this ip is being deleted, no need to update
		klog.Infof("enqueue update for removing finalizer to delete ip %s", ipCR.Name)
		c.updateIPQueue.Add(ipCR.Name)
		return nil
	}
	v4IP, v6IP := util.SplitStringIP(ip)
	if ipCR == nil {
		ipCR = &kubeovnv1.IP{
			Name: ipName,
			Labels: map[string]string{
				util.SubnetNameLabel: subnetName,
				util.NodeNameLabel:   nodeName,
				subnetName:           "",
				util.IPReservedLabel: "false", // ip create with pod or node, ip not reserved
			},
			Finalizers: []string{util.KubeOVNControllerFinalizer},
			Spec: kubeovnv1.IPSpec{
				PodName:     key,
				Subnet:      subnetName,
				NodeName:    nodeName,
				Namespace:   ns,
				IPAddress:   ip,
				V4IPAddress: v4IP,
				V6IPAddress: v6IP,
				MacAddress:  mac,
				PodType:     podType,
			},
		}
		if owner != nil {
			ipCR.OwnerReferences = []metav1.OwnerReference{*owner}
		}
		if err := c.checkSubnetRuntimeFence(ctx); err != nil {
			return err
		}
		if _, err = c.config.KubeOvnClient.KubeovnV1().IPs().Create(ctx, ipCR, metav1.CreateOptions{}); err != nil {
			errMsg := fmt.Errorf("failed to create ip CR %s: %w", ipName, err)
			klog.Error(errMsg)
			return errMsg
		}
	} else {
		newIPCR := ipCR.DeepCopy()
		if newIPCR.Labels != nil {
			// Remove old subnet dynamic label if subnet changed
			oldSubnet := ipCR.Spec.Subnet
			if oldSubnet != "" && oldSubnet != subnetName {
				delete(newIPCR.Labels, oldSubnet)
			}
			newIPCR.Labels[util.NodeNameLabel] = nodeName
			setCurrentIPSubnetLabels(newIPCR.Labels, subnetName)
		} else {
			newIPCR.Labels = map[string]string{
				util.NodeNameLabel: nodeName,
			}
			setCurrentIPSubnetLabels(newIPCR.Labels, subnetName)
		}
		if owner != nil {
			// currently we only set owner for node IP, u2o IP and mcast querier ip,
			// so it's ok to overwrite it here
			newIPCR.OwnerReferences = []metav1.OwnerReference{*owner}
		}
		newIPCR.Spec.PodName = key
		newIPCR.Spec.Namespace = ns
		newIPCR.Spec.Subnet = subnetName
		newIPCR.Spec.NodeName = nodeName
		newIPCR.Spec.IPAddress = ip
		newIPCR.Spec.V4IPAddress = v4IP
		newIPCR.Spec.V6IPAddress = v6IP
		newIPCR.Spec.MacAddress = mac
		newIPCR.Spec.PodType = podType
		if !maps.Equal(newIPCR.Labels, ipCR.Labels) || !reflect.DeepEqual(newIPCR.Spec, ipCR.Spec) ||
			!reflect.DeepEqual(newIPCR.OwnerReferences, ipCR.OwnerReferences) {
			controllerutil.AddFinalizer(newIPCR, util.KubeOVNControllerFinalizer)

			if err := c.checkSubnetRuntimeFence(ctx); err != nil {
				return err
			}
			if _, err = c.config.KubeOvnClient.KubeovnV1().IPs().Update(ctx, newIPCR, metav1.UpdateOptions{}); err != nil {
				err := fmt.Errorf("failed to update ip CR %s: %w", ipName, err)
				klog.Error(err)
				return err
			}
		}
	}
	// The subnet/ippool statistics are refreshed from IP CR watch events, which are not
	// delivered when the CR is already up to date or when an immutable field change (e.g.
	// a MAC regenerated after a controller restart) is rejected by the update handler.
	// Trigger the refresh here so the statistics converge with what IPAM just committed.
	c.enqueueSubnetStatus(subnetName, "IP")
	return nil
}

func (c *Controller) ipAcquireAddress(ip *kubeovnv1.IP, subnet *kubeovnv1.Subnet) (string, string, string, error) {
	key := cache.NewObjectName(ip.Spec.Namespace, ip.Spec.PodName).String()
	portName := ovs.PodNameToPortName(ip.Spec.PodName, ip.Spec.Namespace, subnet.Spec.Provider)
	ipStr := util.GetStringIP(ip.Spec.V4IPAddress, ip.Spec.V6IPAddress)

	var v4IP, v6IP, mac string
	var err error
	var macPtr *string
	if isOvnSubnet(subnet) {
		if ip.Spec.MacAddress != "" {
			macPtr = &ip.Spec.MacAddress
		}
	} else {
		macPtr = new("")
	}

	if ipStr == "" {
		// allocate address
		v4IP, v6IP, mac, err = c.acquireIPAddress(subnet.Name, ip.Name, portName)
		if err == nil {
			return v4IP, v6IP, mac, err
		}
		err = fmt.Errorf("failed to get random address for ip %s, %w", ip.Name, err)
	} else {
		// static address
		v4IP, v6IP, mac, err = c.acquireStaticAddress(key, portName, ipStr, macPtr, subnet.Name, true, "")
		if err == nil {
			return v4IP, v6IP, mac, nil
		}
		err = fmt.Errorf("failed to get static address for ip %s, %w", ip.Name, err)
	}
	klog.Error(err)
	return "", "", "", err
}
