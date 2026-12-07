package ovs

import (
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/ovn-kubernetes/libovsdb/ovsdb"
	"k8s.io/klog/v2"

	"github.com/kubeovn/kube-ovn/pkg/util"
)

const distributedTransitVendor = "kube-ovn-distributed"

func (c LegacyClient) ovnIcCommand(db, bin, address string, cmdArgs ...string) (string, error) {
	start := time.Now()
	cmdArgs = append([]string{fmt.Sprintf("--timeout=%d", c.OvnTimeout), "--db=" + address}, cmdArgs...)
	raw, err := exec.Command(bin, cmdArgs...).CombinedOutput()
	elapsed := float64(time.Since(start) / time.Millisecond)
	klog.V(4).Infof("command %s %s in %vms", bin, strings.Join(cmdArgs, " "), elapsed)
	method := ""
	for _, arg := range cmdArgs {
		if !strings.HasPrefix(arg, "--") {
			method = arg
			break
		}
	}
	code := "0"
	defer func() {
		ovsClientRequestLatency.WithLabelValues(db, method, code).Observe(elapsed)
	}()

	if err != nil {
		code = "1"
		klog.Warningf("%s command error: %s %s in %vms", bin, bin, strings.Join(cmdArgs, " "), elapsed)
		return "", fmt.Errorf("%s, %w", raw, err)
	} else if elapsed > 500 {
		klog.Warningf("%s command took too long: %s %s in %vms", bin, bin, strings.Join(cmdArgs, " "), elapsed)
	}
	return trimCommandOutput(raw), nil
}

func (c LegacyClient) ovnIcNbCommand(cmdArgs ...string) (string, error) {
	return c.ovnIcCommand("ovn-ic-nb", OVNIcNbCtl, c.OvnICNbAddress, cmdArgs...)
}

func (c LegacyClient) GetTsSubnet(ts string) (string, error) {
	subnet, err := c.ovnIcNbCommand("get", "Transit_Switch", ts, "external_ids:subnet")
	if err != nil {
		klog.Error(err)
		return "", fmt.Errorf("failed to get ts subnet, %w", err)
	}
	return subnet, nil
}

// EnsureTransitSwitch creates or updates a transit switch for a distributed
// user subnet. The switch is global in the IC database and is synchronized to
// every availability-zone NB.
func (c LegacyClient) EnsureTransitSwitch(name, subnet, clusterUID string) error {
	if name == "" || subnet == "" || clusterUID == "" {
		return errors.New("distributed transit switch requires a name, CIDR and cluster UID")
	}
	args := []string{
		MayExist, "ts-add", name, "--", "set", "Transit_Switch", name,
		fmt.Sprintf("external_ids:distributed-cidr=%q", subnet),
		fmt.Sprintf("external_ids:vendor=%q", distributedTransitVendor),
		fmt.Sprintf("external_ids:distributed-cluster=%q", clusterUID),
		"--", IfExists, "remove", "Transit_Switch", name, "external_ids", "subnet",
	}
	if _, err := c.ovnIcNbCommand(args...); err != nil {
		return fmt.Errorf("ensure transit switch %s: %w", name, err)
	}
	return nil
}

// ListDistributedTransitSwitches maps names to the UUIDs of their rows in IC NB.
func (c LegacyClient) ListDistributedTransitSwitches(clusterUID string) (map[string]string, error) {
	if clusterUID == "" {
		return nil, errors.New("distributed transit switch list requires a cluster UID")
	}
	output, err := c.ovnIcNbCommand("--format=csv", "--data=bare", "--no-heading", "--columns=name,_uuid",
		"find", "Transit_Switch", fmt.Sprintf("external_ids:vendor=%q", distributedTransitVendor),
		fmt.Sprintf("external_ids:distributed-cluster=%q", clusterUID))
	if err != nil {
		return nil, fmt.Errorf("list distributed transit switches: %w", err)
	}
	switches := make(map[string]string)
	for _, row := range splitNonEmptyLines(output) {
		name, uuid, ok := strings.Cut(row, ",")
		if !ok || !strings.HasPrefix(name, "dist-ts-") || !ovsdb.IsValidUUID(uuid) {
			return nil, fmt.Errorf("unexpected distributed transit switch row %q", row)
		}
		switches[name] = uuid
	}
	return switches, nil
}

// DeleteTransitSwitch removes a row by UUID so a replacement with the same name is unaffected.
func (c LegacyClient) DeleteTransitSwitch(uuid string) error {
	if _, err := c.ovnIcNbCommand(IfExists, "ts-del", uuid); err != nil {
		return fmt.Errorf("delete transit switch %s: %w", uuid, err)
	}
	return nil
}

func (c LegacyClient) GetTs() ([]string, error) {
	cmd := []string{
		"--format=csv", "--data=bare", "--no-heading", "--columns=name",
		"find", "Transit_Switch",
		fmt.Sprintf("external-ids:%s=%s", ExternalIDVendor, util.CniTypeName),
	}
	output, err := c.ovnIcNbCommand(cmd...)
	if err != nil {
		klog.Errorf("failed to list transit switch: %v", err)
		return nil, err
	}
	return splitNonEmptyLines(output), nil
}
