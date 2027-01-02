# Logging traffic denied by SecurityGroups

A SecurityGroup drops the IP traffic of its ports that none of its rules
allows. By default, the ACLs of the shared `kubeovn_deny_all` port group drop
this traffic for the ports of all SecurityGroups, and they do not log it.

Set `logDenied` on a SecurityGroup to log this traffic, with the name of the
SecurityGroup, for example to troubleshoot a SecurityGroup or to keep a record
of denied connections:

```yaml
apiVersion: kubeovn.io/v1
kind: SecurityGroup
metadata:
  name: tenant-a
spec:
  logDenied: true
  logDeniedRate: 100
  ingressRules:
    - ipVersion: ipv4
      protocol: tcp
      portRangeMin: 443
      portRangeMax: 443
      priority: 1
      remoteType: address
      remoteAddress: 0.0.0.0/0
      policy: allow
  egressRules:
    - ipVersion: ipv4
      protocol: all
      priority: 1
      remoteType: address
      remoteAddress: 0.0.0.0/0
      policy: allow
```

| Field | Description |
| --- | --- |
| `logDenied` | Log the traffic of the group's ports that no SecurityGroup rule allows. |
| `logDeniedRate` | Maximum number of denied packets logged per second on each node. `0`, the default, logs every denied packet. |

## How it works

The ports of a SecurityGroup that sets `logDenied` leave `kubeovn_deny_all`
for a port group of their own, `ovn.sg.<name>_deny`, where `<name>` is the
name of the SecurityGroup with `-` replaced by `.`. This port group has the
same drop ACLs as `kubeovn_deny_all`, at the same priority and in every
SecurityGroup tier, so the traffic that is dropped does not change. Its ACLs
also log the packets they drop, with the name of the SecurityGroup and
severity `warning`. OVN limits ACL names to 63 characters, so longer names are
truncated.

A port can be in several SecurityGroups, but only in one of these port groups.
If more than one of its SecurityGroups sets `logDenied`, the denied traffic of
the port is logged with the name of the first of them in the port's list of
SecurityGroups, which for a Pod is the order of its
`ovn.kubernetes.io/security_groups` annotation. Ports whose SecurityGroups do
not set `logDenied` stay in `kubeovn_deny_all`.

When `logDeniedRate` is set, a meter limits the logs of the SecurityGroup to
that number of packets per second on each node. All the ports of the
SecurityGroup on a node share the limit, and SecurityGroups do not share
limits, so the denied traffic of one SecurityGroup does not prevent that of
another from being logged. Packets over the limit are still dropped, but not
logged.

Unsetting `logDenied`, or deleting the SecurityGroup, moves its ports back to
`kubeovn_deny_all`, or to the port group of another of their SecurityGroups
that sets `logDenied`, and removes its port group and meter. Ports are moved
between these port groups in a single OVN Northbound transaction, and a port
group is removed only after its ports have moved, so the traffic of a port is
never allowed in between.

## Reading the logs

`ovn-controller` writes the logs on the node of the port, to
`/var/log/ovn/ovn-controller.log`, which the `ovs-ovn` Pod of the node also
prints. The `direction` is `to-lport` for traffic to the port, and
`from-lport` for traffic from the port:

```text
2026-01-01T00:00:00.000Z|00042|acl_log(ovn_pinctrl0)|WARN|name="tenant-a", verdict=drop, severity=warning, direction=to-lport: tcp,vlan_tci=0x0000,dl_src=...,dl_dst=...,nw_src=10.16.0.5,nw_dst=10.16.0.9,...,tp_src=41234,tp_dst=22,tcp_flags=syn
```

## Limitations

Only the traffic that no rule allows is logged. Traffic that matches a rule
whose policy is `drop` is not logged.
