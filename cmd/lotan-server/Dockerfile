# registry.rinn.io/lotan-server (and, for the bridge line, registry.rinn.io/shachar-server): the
# lotan scheduler hub, one static binary and nothing else.
#
# The build context is created by .config/mise/scripts/lotan-server-image.sh and holds exactly
# one file: `lotan-server`, the checksum-verified linux-amd64 server binary of a published release
# (the `lotan-server-<version>` asset of a vX.Y.Z release, or the `shachar-server-<version>` asset
# of a shachar/X.Y.Z release, renamed on copy). No toolchain runs here; the image never recompiles
# the source. The binary is CGO-free, writes no files and makes no outbound TLS, HTTP or DNS calls,
# so scratch needs no certificates, libc or shell.
FROM scratch
COPY --chmod=0755 lotan-server /lotan-server
# Expand: deployments that still exec /shachar-server keep working. Scratch has no shell to create a
# symlink, so the same binary is copied under the old path (identical bytes, same entrypoint).
COPY --chmod=0755 lotan-server /shachar-server
USER 65532:65532
# Listens on :7420 (all interfaces) by default; HTTP/1.1 and h2c (gRPC) share the one port.
EXPOSE 7420
ENTRYPOINT ["/lotan-server"]
CMD ["serve"]
