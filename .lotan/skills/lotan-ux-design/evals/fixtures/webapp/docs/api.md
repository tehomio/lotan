# Settings API (v1)

All endpoints need a session cookie. Times are RFC 3339 UTC.

## Personal API tokens

### `GET /api/v1/tokens`

Lists the caller's tokens, newest first. Response `200`:

```json
{
  "tokens": [
    {"id": "tok_8f2", "name": "CI deploy", "scopes": ["repo:read", "deploy"],
     "created_at": "2026-09-01T10:00:00Z", "last_used_at": "2026-12-20T08:12:00Z",
     "expires_at": null, "revoked_at": null}
  ],
  "next_cursor": null
}
```

Supports `ETag` / `If-None-Match`; a `304` means the cached list is current.

### `DELETE /api/v1/tokens/{id}`

Revokes one token immediately. `204` on success, `404` if the token does not
exist, `409` if it is already revoked. Revocation cannot be undone.

There are no other token endpoints.
