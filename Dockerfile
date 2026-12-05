FROM golang:1.27.4-alpine3.24 AS build

WORKDIR /src
RUN apk add --no-cache ca-certificates
COPY . /src/rivergate-operator
RUN mkdir -p /src/rivergate-sdk-go
COPY --from=rivergate-sdk-go go.mod /src/rivergate-sdk-go/go.mod
COPY --from=rivergate-sdk-go client.go /src/rivergate-sdk-go/client.go
WORKDIR /src/rivergate-operator
RUN go mod download
RUN CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/rivergate-operator ./cmd/rivergate-operator

FROM alpine:3.24
RUN apk add --no-cache ca-certificates && adduser -D -u 65532 rivergate
COPY --from=build /out/rivergate-operator /usr/local/bin/rivergate-operator
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/rivergate-operator"]
