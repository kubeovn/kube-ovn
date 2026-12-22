#!/usr/bin/env bash

set -u

# Remove shared-VIP forwarding state before a gateway Pod terminates. The FRR
# sidecar uses its own preStop hook to withdraw the advertised VIP routes.
for family in 4 6; do
  if [ "${family}" = 4 ]; then
    firewall=iptables
  else
    firewall=ip6tables
  fi

  for table_chain in "nat VEG-SHARED-SNAT-${family}" \
    "filter VEG-SHARED-OUTBOUND-${family}" \
    "filter VEG-SHARED-INBOUND-${family}"; do
    table=${table_chain%% *}
    chain=${table_chain#* }
    "${firewall}" -t "${table}" -F "${chain}" 2>/dev/null || true
  done
done
