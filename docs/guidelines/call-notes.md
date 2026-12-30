# Call notes and protected tools

An upstream server usually sees one shared credential for every call that
comes through toolyard. That is enough for most tools. A tool that changes
something sensitive may need more: which person stands behind this call, and
did a person approve it? Two marks on a tool's definition ask toolyard for
that. This page is for the people who write such a server, and for the
admins who run toolyard in front of it.

## The two marks

The server sets them in the tool's `_meta`, in its `tools/list` answer:

| `_meta` key | Value | What toolyard does |
|---|---|---|
| `toolyard/callNote` | `true` | Every `tools/call` of this tool carries a **call note**: a signed statement of who makes the call. |
| `toolyard/protect` | `"ask"` | A person decides each call, unless a policy on this very tool allows it. The tool also gets a call note. |
| `toolyard/protect` | `"human"` | A person decides each call, whatever a policy allows. The tool also gets a call note. |

```json
{
  "name": "start_release",
  "inputSchema": { "type": "object", "properties": { "service": { "type": "string" } } },
  "_meta": { "toolyard/callNote": true, "toolyard/protect": "ask" }
}
```

Both marks only restrict, so toolyard takes them from any server. A
`toolyard/protect` value it does not know counts as `"human"`. toolyard reads
the marks from the live tool list and follows a catalog refresh; a job that
waited takes the tool as it is when it starts. The check and the note belong
to the tool, so they are the same on every path to it: a direct call,
`tools.execute`, a code-mode script, an async job, a grant from the Inbox,
and a call held by the approval bus.

## Protected tools

What decides a call to a protected tool, in this order:

1. **A `deny` wins**, on the tool or on its whole server. (On an ordinary
   tool, a rule on the tool beats its server's `deny`. Here it does not.)
2. **A rule on the tool itself** decides next: `ask`, and with `"ask"` also
   `allow`. With `"human"`, a stored `allow` has no effect; the dashboard says
   so when a person sets it.
3. **Everything else asks a person**: no rule, or an `allow` on the server.

**Only a person's own decision counts**: on the dashboard, with a passkey,
from their own notification, or in Slack from the account that is connected to
them. toolyard checks this again when the call runs.
An approval that an operator token (a program), a learned auto-approval rule
or a Telegram chat gave does not open a protected tool: nothing is sent, the
audit log gets a `call.denied` row (decision `refused`) with the arguments and
no `call.allowed` row, and the grant is used up. The answer's structured
content has the `status` `approval_not_by_a_person` and `executed: false`.

The approval card shows the real values of such a call open, above the agent's
own words, and marks every character that is not plain English text. Spaces
stay as they are, so `"a b"` and `"a  b"` look like the two names that they are.
In Slack, a call is accepted only in the window that shows all its values; a
request that does not fit there is decided on the dashboard.

`tools.search`,
`inbox.check`, `policies.list` and `policies.explain` show the same answer
that the call gets, and `policies.list` and `policies.explain` name the mark
as `protect`.

An admin's agent may only make a protected tool stricter with `policies.set`
and `policies.clear` (allow → ask → deny). A person on the dashboard may set
any policy. See [access-tools.md](access-tools.md#the-ask-rule).

A gateway integration that calls a tool by itself, with no agent or person
behind it, never runs a protected tool.

Two things to know before you rely on a `deny`:

- **A tool without the mark is not protected**, whatever server it is on. The
  ordinary order holds for it, so an `allow` on that one tool beats a `deny`
  on its server. To block it, deny the tool itself.
- **With several nodes, a policy change can take up to 30 seconds to reach
  every node** when a message between them is lost. Normally it takes effect
  at once.

## The call note

The note is the value of one HTTP request header on that one `tools/call`:

```
Toolyard-Call-Note: <compact JWS>
```

It is a compact JWS (RFC 7515) signed with Ed25519. Its header:

```json
{ "alg": "EdDSA", "typ": "toolyard-call+jwt", "kid": "0123456789abcdef" }
```

`kid` is the first 16 hexadecimal characters of the SHA-256 of the raw
32-byte public key. The payload, with every field always present:

```json
{
  "v": 1,
  "iss": "toolyard",
  "aud": "releases",
  "iat": 1700000000,
  "exp": 1700000060,
  "jti": "dispatch_5f0c6a0e-2f3b-4c55-9d5e-0d6c3f1b7a10",
  "tool": "start_release",
  "args": { "service": "web" },
  "agent": { "id": "ag_1", "name": "release helper" },
  "session": { "id": "thread-1", "kind": "t3" },
  "owner": { "user_id": "u_1", "clerk_user_id": "user_1", "email": "ana@example.com" },
  "approval": {
    "request_id": "rq_1",
    "call_id": "start",
    "grant_id": "gr_1",
    "via": "dashboard",
    "decided_at": 1699999990000,
    "exact": true,
    "decider": { "user_id": "u_1", "clerk_user_id": "user_1", "email": "ana@example.com" }
  }
}
```

| Field | Meaning |
|---|---|
| `aud` | The server's name in toolyard. |
| `iat`, `exp` | Unix seconds. A note is valid for 60 seconds. |
| `jti` | The id of this one dispatch. The audit log has the same id (`dispatch_id`). |
| `tool`, `args` | The tool's own name, and the arguments exactly as they are sent. Compare `args` as JSON values, not as text. |
| `agent` | The caller, from toolyard's own record. A person who runs a tool on the dashboard is `dashboard:<user id>`. |
| `session` | The session the call belongs to, or `null`. **This is the caller's own word.** Use it to find the call again, never as proof. |
| `owner` | The person who owns the agent, read from the user record when the note is made. |
| `approval` | The decision that let the call run, or `null` when a policy allowed it. |
| `approval.via` | How the call was approved. It names the real instrument, never "a grant". A person: `dashboard`, `dashboard_batch` (one click for several requests), `passkey`, `push_token` (their notification), `slack` (a button of the Inbox's Slack app, pressed from the account that is connected to them). Not a person toolyard can name: `operator` (an operator token, so a program), `auto_rule` (a learned rule), `telegram` (a chat account). The note of a protected tool never has one of the last three, because toolyard refuses the call; the note of a tool with only `toolyard/callNote` can. |
| `approval.exact` | `true` only when the approval pinned every argument of this call to one value and named no other. A range, a prefix, a list of choices or a free value makes it `false`. A call held by the approval bus is always `false`. |
| `approval.decided_at` | Unix milliseconds. |
| `approval.decider` | The person who decided. Its fields are empty when no person did. |

### How a server checks a note

1. Refuse a call with no note, or with more than one.
2. Check that `alg` is `EdDSA`, `typ` is `toolyard-call+jwt` and `kid` is the
   key you know. Then verify the signature. Never choose the algorithm from
   the note.
3. Check `v` (1), `iss` (`toolyard`), `aud` (your server's name in toolyard)
   and the time (`iat`, `exp`).
4. Check that `tool` is the tool that was called, and that `args` equal the
   arguments you received.
5. Accept each `jti` once. Keep the ones you saw for at least as long as a
   note is valid.
6. Check `owner` against your own records. toolyard says who the person is;
   what that person may do on your server is your decision.
7. When the tool needs an approval, check `approval` too: `via` is one that
   you accept, `exact` is `true`, and `decider` is a person who may approve.

A valid note is not a permission. It says who asks and what was decided.

### When toolyard refuses the call

toolyard makes the note right before it sends the call, when the connection
to the server is ready. If the server lost its session and toolyard sends the
call once more, that second request carries a new note with the same `jti`.
When toolyard cannot make a note, it sends nothing, the call fails with the
reason, and the audit log gets a `call.failed` row (decision `refused`) with
the arguments. That happens when:

- the caller has no owner, or the owner or the agent is blocked;
- the owner has no Clerk user id, because they never signed in with Clerk;
- the person who approved the call is no longer active, or the approval's
  record cannot be read;
- the note would be longer than 4096 bytes (long arguments);
- the server is not an HTTP server (a stdio process gets no headers);
- toolyard has no usable signing key.

The answer's structured content has the `status` `call_note_unavailable` and
`executed: false`. It has them also when the audit row of the refusal could not
be saved; the answer then ends with a warning, which names the dispatch when
toolyard had already started one. A grant that let the call through is used up
by a refusal. Ask again.

The note itself is never logged, audited or returned to the agent. No server
configuration can set the header: a static, OAuth or identity header with
this name, in any letter case, is dropped.

## The signing key

`GET /v1/call-note/key` answers the public key. It needs no session:

```json
{ "kid": "0123456789abcdef", "alg": "EdDSA", "crv": "Ed25519", "x": "<base64url, the raw 32-byte public key>" }
```

It answers `404` while notes are off. **Pin the key** in the server that
checks the notes: copy `kid` and `x` once into its configuration. A server
that reads the key again at every start trusts whoever answers at that
address.

toolyard makes the key at its first start. The private half is one
`server_keys` row (purpose `call-note-v1`), sealed with `secrets.key`, and
every replica uses the same row. When the key cannot be opened, toolyard logs
`call notes are off: …` and refuses the tools that need a note; everything
else runs.

To replace the key, stop toolyard, delete that row
(`DELETE FROM server_keys WHERE purpose = 'call-note-v1'`), and start it
again. Then pin the new key: until you do, the server refuses every note.
