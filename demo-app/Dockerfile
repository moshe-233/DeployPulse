FROM golang:1.27.4-alpine AS builder
WORKDIR /src
COPY main.go faults.go metrics.go ./
RUN CGO_ENABLED=0 GOOS=linux GOTOOLCHAIN=local go build \
    -trimpath -ldflags="-s -w" -o /out/demo-app main.go faults.go metrics.go

FROM scratch
COPY --from=builder /out/demo-app /demo-app
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/demo-app"]
