# registry.rinn.io/shachar-server: the shachar scheduler hub, one static binary and nothing else.
#
# The build context is created by .config/mise/scripts/shachar-server-image.sh and holds exactly
# one file: `shachar-server`, the checksum-verified linux-amd64 binary of a published shachar
# release. No toolchain runs here; the image never recompiles the source. The binary is CGO-free,
# writes no files and makes no outbound TLS, HTTP or DNS calls, so scratch needs no certificates,
# libc or shell.
FROM scratch
COPY --chmod=0755 shachar-server /shachar-server
USER 65532:65532
# Listens on :7420 (all interfaces) by default; HTTP/1.1 and h2c (gRPC) share the one port.
EXPOSE 7420
ENTRYPOINT ["/shachar-server"]
CMD ["serve"]
