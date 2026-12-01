# Decouple OVN central component startup

This change separates the OVN central process lifecycles inside the existing
pod. The design and rollout constraints are kept here because the recovery
behavior depends on more than the container names.

## Problem

The `ovn-central` container currently starts NB, SB, and northd from one
`start-db.sh` process. In raft mode, that process runs the NB pre-check and the
SB pre-check before it starts either database. A failed pre-check therefore
blocks a healthy database in the same pod.

For example, after a three-node cold start:

```text
A: NB damaged, SB healthy   -> the container exits before SB listens
B: NB healthy, SB damaged   -> the container exits before NB listens
C: both healthy             -> starts
```

The damaged NB on A needs both other NB members, while the damaged SB on B
needs both other SB members. A and B consequently wait for listeners that
their own containers never start.

This proposal targets that process-level dependency. It does not change the
OVSDB raft protocol or claim to recover data when the required replicas are
unavailable.

## Pod shape

Keep the existing StatefulSet, pod DNS names, volumes, database paths, and raft
addresses. The implementation splits only the processes inside each pod:

```text
ovn-central pod
├── ovn-nb                # NB pre-check, recovery, and foreground server
├── ovn-sb                # SB pre-check, recovery, and foreground server
├── ovn-northd            # waits for local NB and SB, then runs northd
└── ovn-central           # labels, header backup, compact, and northd lock
```

The pod uses a shared process namespace so the existing leader manager and TLS
reload code can observe and manage the database and northd processes. The
manager is still named `ovn-central` to preserve existing `kubectl exec` and
diagnostic behavior.

Resource requests and limits are configured per component so the pod keeps the
legacy aggregate budget instead of multiplying it by four.

The important boundary is the independent NB/SB lifecycle, rather than the
number of containers. Creating three containers while retaining one
cross-database entrypoint, init container, or health check would preserve the
deadlock.

## Required lifecycle changes

### NB and SB

Each database container must:

1. run only its own `ovn_db_pre_start` path;
2. never stop or pre-check the other database;
3. preserve the existing database file, header, SID, CID, local-config DB,
   client port, and raft port;
4. run a real foreground process (or a dedicated supervisor), because the
   current `ovn-ctl start_*` calls daemonize and `start-db.sh` remains alive by
   running `kube-ovn-leader-checker`;
5. remain alive while the database is joining or catching up.

NB and SB must be able to listen before northd is available.

### northd

The northd container must wait for the local NB and SB endpoints, then start
northd with the existing connection addresses. northd readiness may depend on
both databases, but database startup must not depend on northd readiness.

### Leader manager

The current manager also performs work beyond a simple liveness check:

- NB/SB leader labels used by the `ovn-nb` and `ovn-sb` Services;
- northd leadership and lock stealing;
- raft header backups;
- compaction and related maintenance.

Those responsibilities need explicit partial-state handling. A missing northd
must not prevent NB/SB labels or header backups from being updated. A manager
must also avoid cross-container `ovn-ctl stop/status` calls that assume a
shared PID namespace.

## Probes and services

The current `ovn-healthcheck.sh` checks northd, NB, and SB together. Replace it
with component-specific probes:

```text
NB readiness/liveness     -> local NB process and NB raft/storage state
SB readiness/liveness     -> local SB process and SB raft/storage state
northd readiness          -> northd plus usable local NB and SB
```

Use a `startupProbe`, or equivalent recovery grace period, so a large snapshot
or a joining member is not killed by liveness before it can converge.

Keep the HCP headless Service's not-ready address publication and the existing
leader-label selectors. The labels must be maintained while northd is still
starting, because clients use the NB/SB Services independently.

## Failure behavior

With independent NB/SB startup, the cross-database case becomes:

```text
A: SB starts; NB waits for B/C and rebuilds
B: NB starts; SB waits for A/C and rebuilds
C: NB and SB start
northd: starts on each pod only after its local NB and SB are usable
```

This does not make the following cases automatically recoverable:

- zero-length or unreadable database identity files;
- two damaged replicas of the same database with only one reachable peer;
- an unavailable C node or a blocked raft/client network;
- invalid or missing recovery headers on an existing damaged database;
- loss of all database history.

## Rollout and compatibility

The implementation remains in the existing pod and StatefulSet. This preserves
stable pod DNS, PVCs, security context, and raft membership. Do not move NB and
SB to separate StatefulSets: that would require
new identity, storage, Service, certificate, upgrade, and rollback contracts.

The rollout must verify that old PVC contents can be reused and that a mixed
old/new revision does not leave two managers fighting over labels, headers, or
northd locks. TLS reload, logs, `kubectl ko`, diagnostics, and container names
must be updated together with the chart.

## Acceptance plan

Before merging the implementation, run the following against a real three-node
raft cluster:

1. A NB damaged, B SB damaged, C healthy, all nodes cold-started;
2. one damaged database and both databases damaged on one node;
3. both replicas of one database damaged (expected to remain blocked);
4. zero-length database files (expected to remain blocked);
5. randomized startup order and temporary client/raft network loss;
6. prolonged joining or snapshot catch-up with probes enabled;
7. NB/SB leader labels and Service endpoints before northd is ready;
8. TLS reload and individual NB, SB, and northd container restarts;
9. rolling upgrade, rollback, and reuse of existing PVC data.

The implementation PR and its CI should include the exact recovery logs, final
SID/CID and raft membership checks, probe transitions, and Service endpoint
evidence.

The same process-level split now applies to the interconnection server. Its pod
contains `ovn-ic-server` as the manager plus independent `ovn-ic-nb` and
`ovn-ic-sb` containers. IC has no northd process; the manager keeps the
`--isICDBServer=true` leader checks and Transit Switch reconciliation.
