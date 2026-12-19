# metal-console

`metal-console` provides access to the serial console of metal machines.
This is achieved by acting as a bridge between ssh and the console protocol of the concrete machine.
It will support either libvirt based console access, which is used in the development environment.
On real hardware ipmi based lanplus sol (Serial Over LAN) will be used.

To access the console execute:

```bash
ssh -i <private key> <uuid of the machine>@<hostname of metal-console server>
```

The metal-console will then lookup the given username as machine uuid on metal-api, request which console protocol to use.
If the machine uuid is a valid machine, it will then use the provided private key to authenticate against the ssh public key stored in the metal-api for this machine. If access is granted, the user will have access to the console.

`metal-console` figures out in which partition the machine is located and then opens a tls socket connection to `metal-bmc` running on the management server in this partition. `metal-bmc` checks if the tls client certificate matches. If this is the case, it looks up the machine ipmi details from `metal-api` and starts a ipmi sol session to the machine.

For a high-level architecture overview of this component please refer to [ARCHITECTURE.md](./ARCHITECTURE.md).

## Configuration

The `metal-console` can be configured through environment variables.
Every configuration needs to be prefixed with `METAL_CONSOLE_`.

All configuration options can be found in the implementation [internal/console/spec.go](./internal/console/spec.go).

## Possible access patterns

| machine state      | who wants access | allowed | how is access granted                                                                                                       |
|--------------------|------------------|---------|-----------------------------------------------------------------------------------------------------------------------------|
| waiting machine    | end user         | no      | only admins can connect to waiting machines                                                                                 |
| waiting machine    | admin editor     | yes     | provided token is checked if it contains admin editor rights                                                                |
| allocated machine  | end user         | yes     | allowed if token rights allow fetching this machine and provided ssh keys match publickeys stored in the machine allocation |
| allocated machine  | admin editor     | yes     | provided token is checked if it contains admin editor rights                                                                |
| allocated firewall | end user         | no      | denied because only admins are allowed to connect to firewall                                                               |
| allocated firewall | admin editor     | yes     | provided token is checked if it contains admin editor rights                                                                |

## Local test environment

[test/](test/README.md) contains a docker compose environment with metal-console, metal-bmc, a fake metal-apiserver and a fake bmc.
It is used by the integration tests (`make -C test test`) and to try the console flow manually (`make -C test up console-admin`).

## TODO

- If a second console access starts to same machine, kill existing one
