# registry.infra.internal.tehom.io/lotan-server: the lotan scheduler hub, one static binary on a
# distroless git base.
#
# The build context is created by .config/mise/scripts/lotan-server-image.sh and holds exactly
# one file: `lotan-server`, the checksum-verified linux-amd64 server binary of a published vX.Y.Z
# release (the `lotan-server-<version>` asset). No toolchain runs here; the image never recompiles
# the source.
#
# The base is the digest-pinned, distroless-style cgr.dev/chainguard/git image: git and the system
# CA certificates (the hub's mirror and forge HTTPS calls need them), and no `gh`. The upstream base
# does ship /bin/sh; it is not used: the ENTRYPOINT is exec-form and the server never shells out.
# Renovate tracks the digest (renovate.json, the container-base-images group). The entrypoint
# replaces the upstream `/usr/bin/git` entrypoint; `git` stays available via --entrypoint.
#
# The runtime contract is a read-only root filesystem with no capabilities: the hub writes only to
# its --workspace-dir, --db-dsn / --token-file directory (e.g. /var/lib/lotan-server), and /tmp,
# which must be writable emptyDir (or tmpfs / named volume) mounts. HOME is unset or "/" under that
# contract; the server handles that without writing to the image. /var/lib/lotan-server is
# pre-created owned by 65532:65532 so Docker seeds named volume ownership on first mount.
FROM scratch AS data-dir
WORKDIR /var/lib/lotan-server

FROM cgr.dev/chainguard/git:latest@sha256:8f3c3031be06e02f57e04d285a8215e3c42f3716f295e8d1e30317b00532700b
COPY --chmod=0755 lotan-server /lotan-server
COPY --from=data-dir --chown=65532:65532 /var/lib/lotan-server /var/lib/lotan-server
USER 65532:65532
# Listens on :7420 (all interfaces) by default; HTTP/1.1 and h2c (gRPC) share the one port.
EXPOSE 7420
ENTRYPOINT ["/lotan-server"]
CMD ["serve"]
