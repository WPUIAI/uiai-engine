# Protected native authentication broker

This opt-in REST route completes a narrowly approved credential or OTP form while
ordinary browser actions remain paused. It does not export a resume token, accept
caller-asserted authority, or declare that a provider account is authenticated.

## Deployment boundary

The feature is disabled by default:

```yaml
private_auth:
  enabled: false
  approvals_file: /protected/operator-auth-approvals.json
```

An operator enables it only after establishing authority for this integration.
The approvals file must be a regular, non-symlink file owned by the engine user,
with no group/other permissions (for example mode 0600). It is limited to 64 KiB
and 64 permits. Unix ownership is verified; Windows currently fails closed until
an equivalent ACL verifier exists. Protect the parent directory as operator-only.

This is an explicit **operator execution permit**, not a Focusa CRED grant, EPWA
publication, product entitlement, or canonical operation approval. Those gates
remain separate. An operator must not invent references to imply their approval.
No public or private endpoint creates these permits. The route is broker-to-server
only: an authenticated native client identity is required and requests carrying
an Origin header are refused. It is deliberately not a generic browser click,
evaluation tool, or public human-takeover surface.

## Permit file

The schema is `uiai.private_auth_operator_approvals.v1`, with a `grants` array.
Every permit requires these exact fields:

| Field | Meaning |
| --- | --- |
| `id`, `revision` | Unique permit ID and positive revision. |
| `authority_kind` | Must be `operator_approval`. |
| `approval_ref`, `scope_ref` | References to real approval and the exact authorized operation. |
| `client_id`, `actor_ref`, `session_id` | Exact authenticated broker, actor and live UIAI session. |
| `origin`, `login_path` | Exact HTTPS origin and path; no wildcard, credentials, query or fragment. |
| `challenge_class`, `challenge_at` | Current native `credential_form` or `otp_input` challenge and detection timestamp. |
| `input_selectors`, `submit_selector` | One to four exact bound input selectors and the same form's submit button. |
| `issued_at`, `expires_at`, `revoked` | UTC timestamps, maximum one-hour lifetime, and current revocation flag. |

Only explicitly private-URL-enabled deployments accept HTTP loopback origins for
isolated fixtures. Normal deployments require HTTPS. Unknown JSON fields,
duplicate selected permit IDs, expired/revoked permits, symlinks and unsafe file
permissions are rejected. Current file contents are reloaded before input and
reconciliation; a changed permit cannot reuse an earlier admission.

## Native flow

1. Open the exact authorized session and observe its native challenge metadata.
2. Retrieve credentials inside the protected broker and fill them with
   `/api/session/{id}/fill_secret`. Do not place values in the permit, a transcript
   or a general tool result. The native bound-secret registry must contain every
   submitted value.
3. Provision the exact short-lived permit in the protected file.
4. An authenticated broker calls `POST /api/session/{id}/auth/private` with only:

   ```json
   {"grant_ref":"operator-provisioned-id","operation":"submit"}
   ```

5. The native owner verifies the live origin, path, challenge, actor, inputs and
   form. It rejects different visible inputs, cross-origin form actions and
   visible CAPTCHA. It revalidates authority and uses the existing native
   browser-input path, preserving trusted user activation rather than DOM click.
6. Re-observe the provider. For delayed or uncertain results use the **same**
   permit with `operation: "reconcile"`; this never clicks again. A repeated
   `submit` is fenced. Do not mint a replacement permit to replay an uncertain
   effect.

New OTP, CAPTCHA, WebAuthn, provider rejection or payment-authentication gates
remain pending. OTP requires a new exact permit for the newly observed challenge;
this route does not solve CAPTCHA, approve payments or weaken those gates.

Receipts use `uiai.private_auth_use_receipt.v1` and contain metadata only.
`attempted` fences uncertain dispatch, and `submitted` means the native action
returned successfully, **not** that the provider accepted credentials. The receipt
explicitly reports `authenticated_account_verified: false`. Verify the rendered
authenticated account separately before claiming login or changing settings.

## Verification

Focused admission tests cover identity, exact scope, revocation/expiry, protected
file custody, browser-origin refusal, default-disabled behavior and replay.
Isolated browser fixtures verify trusted native activation, a successful
transition, preserved OTP/CAPTCHA/WebAuthn/SCA gates, unbound values, foreign form
actions, and reconciliation without repeated submission:

```sh
UIAI_AUTH_TESTS=1 go test ./internal/routes -run '^TestPrivateAuth' -count=1 -timeout=90s
```

Fixtures contain synthetic credentials only. Real-provider compatibility and
actual account authentication are separate observations, never inferred from
these checks.
