# metal-bmc for the local console test environment.
# The metal-bmc sources come from the "metal-bmc-src" build context, see docker-compose.yaml.
FROM golang:1.27 AS builder
WORKDIR /work
COPY --from=metal-bmc-src go.mod go.sum ./
RUN go mod download
COPY --from=metal-bmc-src . .
RUN CGO_ENABLED=0 go build -trimpath -o /metal-bmc .

FROM debian:13-slim
# go-hal opens the console of boards of vendor Vagrant with virsh,
# ipmitool is used to deactivate serial-over-lan sessions; both are faked
COPY virsh ipmitool /usr/bin/
COPY --from=builder /metal-bmc /metal-bmc
CMD ["/metal-bmc"]
