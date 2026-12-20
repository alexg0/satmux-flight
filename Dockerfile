# Relay image published by goreleaser. goreleaser puts the binary for each platform in the build context.
FROM alpine:3.20
RUN apk add --no-cache ca-certificates
ARG TARGETPLATFORM
COPY $TARGETPLATFORM/satmux-flight /satmux-flight
EXPOSE 8443
ENTRYPOINT ["/satmux-flight", "relay", "--listen", ":8443"]
