# Proxmox: verifying the PVE API certificate

The Proxmox provider connects to `spec.endpoint` over HTTPS and verifies the
server certificate. By default it trusts the system trust store of the provider
image, which does not contain a private CA such as the one Proxmox VE creates
for itself.

The CA bundle described here is read by provider images built after v0.4.3. In
v0.4.3 and earlier the setting was accepted and ignored: see
[Upgrading](upgrading.md#after-v043-ca-settings-that-were-ignored).

## Trusting a private CA

Set `PROVIDER_CA_BUNDLE`, or the older name `PVE_CA_BUNDLE`, to the **PEM text**
of the CA certificate. It is not a file path. The bundle can hold several
certificates. When both variables have a value, `PROVIDER_CA_BUNDLE` is used.

On a Proxmox VE node the cluster's own CA is `/etc/pve/pve-root-ca.pem`. If you
installed another certificate for the web interface, use the CA that signed it.

Put the CA in a Secret in the Provider's namespace:

```bash
kubectl create secret generic proxmox-ca --from-file=ca.crt=pve-root-ca.pem
```

and pass it to the provider pod:

```yaml
apiVersion: infra.virtrigaud.io/v1beta1
kind: Provider
spec:
  type: proxmox
  endpoint: https://pve.example.com:8006
  runtime:
    env:
      - name: PROVIDER_CA_BUNDLE
        valueFrom:
          secretKeyRef:
            name: proxmox-ca
            key: ca.crt
```

The variable is read when the provider starts. Restart the provider pod after
you change the Secret.

## Rules

- **The bundle replaces the system trust store.** Only the certificates in the
  bundle are trusted, so a bundle pins the CA. The manager treats the `ca.crt`
  of a Provider's gRPC TLS Secret the same way. If the endpoint uses a
  certificate from a public CA, put that CA in the bundle or set no bundle.
- **The host name is still checked.** The host in `spec.endpoint` must be a name
  or address in the server certificate.
- **A bundle without a valid certificate is an error**, including a variable
  that is set but empty. The provider makes no connection, and its validation
  fails with a message that names the two variables. It never falls back to the
  system trust store. To use the system trust store, unset both variables.
- **`insecureSkipVerify: true` turns verification off, with or without a
  bundle.** Remove it when you set a bundle. An invalid bundle is an error even
  when verification is off.
