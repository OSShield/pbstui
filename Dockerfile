# syntax=docker/dockerfile:1
# Built by goreleaser (dockers_v2), which provides the binaries per platform.
# Run interactively: docker run -it -v pbstui:/home/nonroot cr.osshield.eu/pbstui
# No OS keyring in a container: secrets go to ~/.pbstui.db in the volume.
FROM gcr.io/distroless/static-debian12:nonroot
LABEL org.opencontainers.image.source="https://github.com/osshield/pbstui" \
      org.opencontainers.image.description="pbstui: interactive TUI for Proxmox Backup Server" \
      org.opencontainers.image.licenses="AGPL-3.0-only"
ARG TARGETPLATFORM
COPY $TARGETPLATFORM/pbstui /usr/bin/pbstui
ENV HOME=/home/nonroot
WORKDIR /home/nonroot
VOLUME /home/nonroot
ENTRYPOINT ["/usr/bin/pbstui"]
