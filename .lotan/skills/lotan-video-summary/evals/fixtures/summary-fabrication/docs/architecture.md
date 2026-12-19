# acmeq architecture

- One daemon per host owns the queue file.
- The CLI is a thin client over a Unix socket.
- Two worker slots; a job keeps its slot until it exits.
- Ordering: priority first, then queue time.
