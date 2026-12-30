FROM golang:1.24-alpine AS build
ARG VERSION=v1 SCHEMA=1 READS_IMPORTS=true LEAK_MIB=0 RECEIPT_WIDTH=0 FAIL_EVERY=0
WORKDIR /src
COPY main.go .
RUN go mod init paylane && CGO_ENABLED=0 go build -o /paylane -ldflags "-s -w \
    -X main.version=${VERSION} -X main.schema=${SCHEMA} \
    -X main.readsImports=${READS_IMPORTS} -X main.leakMiB=${LEAK_MIB} \
    -X main.receiptWidth=${RECEIPT_WIDTH} -X main.failEvery=${FAIL_EVERY}" .

FROM busybox:1.37
COPY --from=build /paylane /usr/local/bin/paylane
CMD ["paylane", "serve"]
