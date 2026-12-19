# Local console test environment

Runs the console flow user → metal-console → metal-bmc → bmc locally with docker compose, see [new-architecture.md](../new-architecture.md).
It is used by the integration tests and can be used to try the flow manually.

```mermaid
flowchart LR
  user[ssh client] -->|ssh :2222| console[metal-console]
  bmc[metal-bmc<br/>partition-1] -->|console streams :8080| console
  console --> api[fake-apiserver]
  bmc --> api
  bmc -->|redfish| fakebmc[fake-bmc]
  bmc -->|nsq, unused| nsqd
```

| Service          | Source                                            | Purpose                                                                                     |
|------------------|---------------------------------------------------|---------------------------------------------------------------------------------------------|
| `metal-console`  | this repository                                   | the component under test, legacy fallback disabled                                          |
| `metal-bmc`      | `../../metal-bmc` (override with `METAL_BMC_DIR`) | opens the console streams, serves `partition-1`                                             |
| `fake-apiserver` | [fakes/apiserver.go](fakes/apiserver.go)          | the metal-apiserver calls of metal-console and metal-bmc, tokens and machines are fixed     |
| `fake-bmc`       | [fakes/bmc.go](fakes/bmc.go)                      | redfish api reporting a board of vendor `Vagrant`, so go-hal opens the console with `virsh` |
| `nsqd`           | `nsqio/nsq`                                       | metal-bmc does not start without it                                                         |

The metal-bmc image contains a fake [`virsh`](metal-bmc/virsh), which acts as the serial console of a machine:
every line is echoed back as `echo: <line>`, `exit` ends the console. `ipmitool` is faked as well.

The machines of the fake apiserver:

| Machine                                | Partition     | Notes                                                     |
|----------------------------------------|---------------|-----------------------------------------------------------|
| `00000000-0000-0000-0000-000000000001` | `partition-1` | served by metal-bmc                                       |
| `00000000-0000-0000-0000-000000000002` | `partition-2` | no metal-bmc connected, metal-console rejects the session |

Both are allocated to project `11111111-1111-1111-1111-111111111111` with the ssh key in `.shared/ssh/user-key.pub`.

## Usage

```bash
cd test
make up             # generates tokens, keys and certificates into .shared and starts everything
make logs           # follow the logs of all components

make console-admin  # console of machine 1 as admin
make console-user   # console of machine 1 as project member, authenticated by the ssh key
make console-admin FORCE=true                                       # take over an active session
make console-admin MACHINE=00000000-0000-0000-0000-000000000002     # partition without metal-bmc

make test           # integration tests, starts the environment and stops it afterwards
make test KEEP_ENV=true

make down           # stops everything
make clean          # also removes .shared
```

The ssh port can be changed with `SSH_PORT` (default `2222`).

`.shared` contains the generated tokens (`tokens/{admin,user,bmc,console}`), the user ssh key and the certificates.
They are mounted read-only into the containers and kept across restarts, `make clean` removes them.

The `integration-test` job in `.github/workflows/build.yaml` runs `make test` on every pull request and push to master. It checks out metal-bmc at `METAL_BMC_REF` into `.metal-bmc` and points `METAL_BMC_DIR` there.

## Limitations

- The bmc is faked on the redfish and console level, the IPMI serial-over-lan protocol is not exercised.
- go-hal always exits a console session with code 0, so console exit codes can not be tested.
- The fake apiserver only implements the methods used here, see [fakes/apiserver.go](fakes/apiserver.go).
