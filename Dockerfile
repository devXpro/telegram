# syntax=docker/dockerfile:1
# The Family Hub module image: one static binary on distroless, run as a numeric non-root user. Dependencies are
# vendored: the hub's deployer builds without network secrets.
FROM golang:1.26.11-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS build
ENV CGO_ENABLED=0 GOTOOLCHAIN=local GOFLAGS=-mod=vendor
WORKDIR /src
COPY . .
RUN go build -trimpath -ldflags="-s -w" -o /out/telegram ./cmd/telegram

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/telegram /telegram
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/telegram"]
