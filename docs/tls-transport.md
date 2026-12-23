# TLS certificates and monitoring

## OVN certificate rotation

The controller starts staged rotation of `kube-ovn-tls` by publishing a bundle
that contains the current and next CA. The active certificate and key stay in
place until an operator confirms that every TLS consumer has loaded the bundle.
Include OVN database members, OVN clients and any remote cluster using a copy
of the Secret in this check.

After verifying the reload, set the
`kube-ovn.io/kube-ovn-tls-rotation-ack` Secret annotation to the current
`kube-ovn.io/kube-ovn-tls-rotation-phase` value, followed by a colon and the
current `kube-ovn.io/kube-ovn-tls-cert-hash` value. The controller consumes the
confirmation and switches the active certificate and key. Verify that all
consumers have loaded and can connect with the new certificate, then repeat
with the new phase and hash. The controller removes the previous CA after
this second confirmation. Complete both checks before the current material
expires.

## Secure ServiceMonitors

The v2 chart serves HTTPS for the controller, agent and OVN monitor when
`features.enableSecureServing` is enabled. Each enabled ServiceMonitor needs a
certificate authority and the service name to verify. For example:

```yaml
features:
  enableSecureServing: true
controller:
  serviceMonitor:
    enabled: true
    tlsConfig:
      ca:
        secret:
          name: kube-ovn-metrics-tls
          key: ca.crt
      serverName: kube-ovn-controller.kube-system.svc
```

Use the release namespace instead of `kube-system` when it differs. Use
`kube-ovn-cni` for the agent and `kube-ovn-monitor` for the OVN monitor.
When Prometheus Operator disallows token-file references from ServiceMonitors,
set `serviceMonitor.authorization.credentials` with the name and key of a
Secret containing the bearer token for scraping metrics.
The chart stores the serving certificate in a separate Secret from the OVN
database certificate. The metrics servers reload the serving certificate
after the mounted Secret changes.
