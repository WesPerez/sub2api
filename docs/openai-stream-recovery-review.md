# OpenAI Stream Recovery

## Failure and evidence

A production Responses stream returned HTTP 200, a `response.created` event
containing about 37 KiB of metadata and no output, then an SSE error with
`code=rate_limit_exceeded`. The recovery classifier read nested
`response.error.code` and `error.code`, but not top-level `code`; the message's
`rate limit` also did not match the `rate_limit` fallback. Router therefore
forwarded the stream instead of entering the existing recovery policy. Ops
subsequently recorded 429, which did not change the HTTP 200 already sent.

Commit `85a27fae39f9ba0a2b35c791e998cf873c901eb1` already supported nested SSE
rate-limit recovery. This was a missing supported event shape, not evidence
that the provider recently changed its protocol or that a recent Sub2 release
removed all rate-limit handling.

## Recovery behavior

The classifier recognizes top-level `code` only for `type: error`, preserves
nested-code precedence, and retains the existing account retry policy. Fallback
`response.failed` synthesis preserves the upstream code. Capacity error
sanitization handles the same top-level shape without rewriting genuine rate
limit errors. A `no_capacity` response is classified as request-scoped capacity
shedding only for the supported structured error shape; arbitrary text is not
sufficient.

Before semantic output, recovery can use the configured same-account retry or
account failover. Metadata and keepalive bytes alone are not model output. After
text or tool output, the current stream fails without switching accounts or
mixing responses. Request-scoped capacity failures do not put an account or
pool into cooldown.

An independent cancellation fix prevents compatibility retries in native and
passthrough Responses HTTP loops from starting detached upstream work after the
client has canceled. Already-started responses can still drain terminal usage.

## First-output and idle timeouts

OpenAI first semantic output is controlled by
`gateway.openai_first_output_timeout_seconds`. For `high`, `xhigh`, or `max`
reasoning, a positive `gateway.openai_high_effort_first_output_timeout_seconds`
overrides the regular value; zero inherits it. Zero for the regular value
disables the first-output timer. The deployment target is 30 / 0 seconds.

The first-output clock includes waiting for response headers and semantic
output. Metadata and keepalive comments do not count as semantic output. The
guarded stream keeps pre-output events private until the first complete
semantic event, then disarms the timer and streams normally. On timeout, the
response body closes and the native stream-timeout policy runs. A pre-output
failure may switch to one additional account. Client cancellation or visible
semantic output prevents replay.

Stream idle timeout measures from the last complete upstream line. It invokes
the native timeout policy before and after visible output. A pre-output OpenAI
idle error remains safe for the one-account failover rule; after output, the
gateway sends the stream-timeout event and does not replay partial output.
Account health effects depend on `stream_timeout_settings` and are disabled by
default. The separate session-binding exclusion applies only to structured
`session_binding_invalidated` conflicts. No shared first-output budget spans
queueing, account selection, or retries, and no timeout-specific session
cooldown exists.

The first-output scanner bounds and stages incomplete events before output.
Cancellation closes the upstream body and signals the reader to stop; scanner
cleanup remains asynchronous when a reader does not cooperate. Cancellation
does not establish whether an upstream provider stopped computation or waived
usage.

## Verification contract

For a change to this behavior, use the hosted backend checks selected for the
affected code and preserve exact-source and image identity through release.
Tests should cover supported SSE error shapes, retry boundaries, metadata and
keepalive before output, visible text/tool output, timeout cancellation, account
switch limits, and the independent session-binding exclusion. Do not infer
client-visible timing from response-header timestamps alone.
