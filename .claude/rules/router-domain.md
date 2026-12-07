---
paths:
  - "internal/router/**"
---

## Router Domain Rules

- Router calls its own Twirp API via localhost for routing decisions (PolicyApi, GroupApi, BackendApi, QueryApi). This is intentional — do not bypass with direct DB access.
- Auth token for self-calls uses `boot.Config.Auth.Token` — if this is wrong, routing breaks silently.
- Request types: UiRequest (browser), QueryRequest (Trino SQL), QueryApiRequest (kill/status), ApiRequest (v1/info — currently unimplemented, returns nil).
- Transactions are rejected: any `X-Trino-Transaction-Id` other than empty/"NONE" returns 400.
- Both `X-Trino-*` and `X-Presto-*` headers are accepted (backward compatibility).
- Query records are saved asynchronously via goroutine — failures don't affect client responses but create audit gaps.
- `auth.go:AuthHandler()` validates every BasicAuth caller against the external provider, even on non-delegated ports — never add a username-based skip. Non-delegated ports still pass through requests without BasicAuth.
- Director errors are communicated to ModifyResponse via invalid host trick (`response-error-{code}-{msg}`) since httputil.ReverseProxy doesn't support error return from Director.

For full context: `.agents/skills/repo-skill/modules/domain/router.md`
