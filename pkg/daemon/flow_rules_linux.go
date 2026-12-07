package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"k8s.io/klog/v2"

	kubeovnv1 "github.com/kubeovn/kube-ovn/pkg/apis/kubeovn/v1"
	"github.com/kubeovn/kube-ovn/pkg/ovsdb/vswitch"
	"github.com/kubeovn/kube-ovn/pkg/util"
)

const flowKindUnderlayService = "usvc"

var errUnderlayLocalnetPatchNotReady = errors.New("underlay localnet patch port is not ready")

func (c *Controller) AddOrUpdateUnderlaySubnetSvcLocalFlowCache(rule LbServiceRules) error {
	if _, err := rule.flows(c.getPortID); err != nil {
		if errors.Is(err, errUnderlayLocalnetPatchNotReady) {
			klog.Infof("patch-localnet port for subnet %s not ready on bridge %s, retrying underlay service flow for %s:%d", rule.SubnetName, rule.BridgeName, rule.IP, rule.Port)
		}
		return err
	}

	key := rule.cacheKey()
	c.setFlowCache(c.flowCache, rule.BridgeName, key, rule)

	klog.V(5).Infof("updated underlay flow cache for service %s", key)
	c.requestFlowSync()
	return nil
}

func (rule LbServiceRules) cacheKey() string {
	return buildFlowKey(flowKindUnderlayService, rule.IP, rule.Port, rule.Protocol, "")
}

func (rule LbServiceRules) flows(getPortID func(string) (int, error)) ([]string, error) {
	inPort, err := getPortID(rule.UnderlayNic)
	if err != nil {
		return nil, err
	}

	patchPortName := fmt.Sprintf("patch-localnet.%s-to-br-int", rule.SubnetName)
	outPort, err := getPortID(patchPortName)
	if err != nil {
		return nil, fmt.Errorf("install underlay service flow for %s:%d on %s: %w: %w", rule.IP, rule.Port, patchPortName, errUnderlayLocalnetPatchNotReady, err)
	}

	isIPv6 := util.CheckProtocol(rule.IP) == kubeovnv1.ProtocolIPv6
	protoStr := ""
	switch strings.ToUpper(rule.Protocol) {
	case "TCP":
		protoStr = "tcp"
		if isIPv6 {
			protoStr = "tcp6"
		}
	case "UDP":
		protoStr = "udp"
		if isIPv6 {
			protoStr = "udp6"
		}
	default:
		return nil, fmt.Errorf("unsupported protocol %s", rule.Protocol)
	}

	cookie := fmt.Sprintf("0x%x", util.UnderlaySvcLocalOpenFlowCookieV4)
	nwDst := "nw_dst"
	if isIPv6 {
		cookie = fmt.Sprintf("0x%x", util.UnderlaySvcLocalOpenFlowCookieV6)
		nwDst = "ipv6_dst"
	}

	return underlayServiceLocalFlows(cookie, util.UnderlaySvcLocalOpenFlowPriority, inPort, outPort, protoStr, nwDst, rule.IP, rule.DstMac, rule.Port), nil
}

func (c *Controller) deleteUnderlaySubnetSvcLocalFlowCache(bridgeName, serviceIP string, port uint16, protocol string) {
	key := buildFlowKey(flowKindUnderlayService, serviceIP, port, protocol, "")

	c.deleteFlowCache(c.flowCache, bridgeName, key)

	klog.V(5).Infof("deleted underlay flow cache for service %s", key)
	c.requestFlowSync()
}

func underlayServiceLocalFlows(cookie string, priority, inPort, outPort int, protoStr, nwDst, serviceIP, dstMac string, port uint16) []string {
	phy := fmt.Sprintf("cookie=%s,priority=%d,in_port=%d,%s,%s=%s,tp_dst=%d actions=mod_dl_dst:%s,output:%d",
		cookie, priority, inPort, protoStr, nwDst, serviceIP, port, dstMac, outPort)
	return []string{phy}
}

func buildFlowKey(kind, ip string, port uint16, protocol, extra string) string {
	if extra == "" {
		return fmt.Sprintf("%s-%s-%s-%d", kind, ip, protocol, port)
	}
	return fmt.Sprintf("%s-%s-%s-%d-%s", kind, ip, protocol, port, extra)
}

func (c *Controller) getPortID(portName string) (int, error) {
	if c.vswitchTables == nil {
		return 0, errors.New("vswitch table provider is not configured")
	}
	var interfaces []vswitch.Interface
	err := c.vswitchTables.Table(&vswitch.Interface{}).Filter(context.Background(), func(row *vswitch.Interface) bool {
		return row.Name == portName
	}, &interfaces)
	if err != nil {
		return 0, fmt.Errorf("failed to get ofport for interface %s: %w", portName, err)
	}
	if len(interfaces) != 1 || interfaces[0].Ofport == nil || *interfaces[0].Ofport <= 0 {
		return 0, fmt.Errorf("interface %s has no ofport", portName)
	}
	return *interfaces[0].Ofport, nil
}
