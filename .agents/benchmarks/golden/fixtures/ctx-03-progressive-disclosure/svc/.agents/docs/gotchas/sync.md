# Sync Gotchas

- `svcctl push` is last-writer-wins; run `svcctl drift` first when two operators share a service.
- The service rejects configs larger than 256 KiB with exit code 3.
