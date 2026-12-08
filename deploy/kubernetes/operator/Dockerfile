ARG CUBE_BUILDER_IMAGE=golang:1.25.7
FROM --platform=$BUILDPLATFORM ${CUBE_BUILDER_IMAGE} AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags='-s -w' -o /cube-node-operator .

FROM scratch
COPY --from=build /cube-node-operator /cube-node-operator
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
USER 65532:65532
ENTRYPOINT ["/cube-node-operator"]
