# Network address claims RBAC and admission policy (development builds only)

`config/default` grants the manager no write on `NetworkAddressClaim`. This
overlay adds, for a development manager started with `--dev-network-claims`:

- the ClusterRole and binding `virtrigaud-network-claims` (claims `get`,
  `list`, `watch`, `create`, `update`, `delete`; status `update`, `patch`;
  finalizers `update`; `get` on the policy below, by name);
- the ValidatingAdmissionPolicy `virtrigaud-network-claims` and its binding
  (Kubernetes 1.30+): only the manager's ServiceAccount may create, change or
  delete a claim, cluster administrators included;
- the opt-in ClusterRole `virtrigaud-network-claims-viewer`, bound to nobody.

Apply it as a whole: `kubectl apply -k config/rbac/network-claims`. The
subjects and the policy name the ServiceAccount
`virtrigaud-system/virtrigaud-controller-manager`; edit all three if yours
differs. The manager changes no claim while the installed policy differs from
the one it expects for its own identity. With Helm, use
`experimental.networkClaims` instead. See
[docs/network-address-claims.md](../../../docs/network-address-claims.md).
