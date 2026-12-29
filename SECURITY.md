# Security

This app stores API keys and OAuth tokens for your AI accounts, so security reports are very welcome.

**Please don't open a public issue for a vulnerability.** Use GitHub's private
[security advisory form](https://github.com/Dukko/ai-usage-tracker/security/advisories/new) instead.
You'll get a reply within a week.

## How credentials are protected

- Stored credentials are encrypted with AES-256-GCM.
  - When `TRACKER_SECRET_KEY` is set, the key is derived with PBKDF2-SHA256 (600,000 rounds) using a random
    16-byte `secret.salt` in the data directory. Each `AUT2` ciphertext embeds its salt, so stored credentials
    remain decryptable with `TRACKER_SECRET_KEY` even if `secret.salt` is absent. Legacy raw SHA-256
    ciphertexts still decrypt and are re-encrypted to `AUT2` on startup.
  - When `TRACKER_SECRET_KEY` is unset, a random 32-byte `secret.key` is created in the data directory.
  - Anyone with both the database and the key (or passphrase) can read stored credentials, so back them up
    separately and keep the data volume private.
- Claude subscription OAuth uses Claude Code's public client scopes (`org:create_api_key user:profile user:inference`).
  Those scopes grant broader access than read-only usage checks, including creating API keys and making
  inference calls, so treat database and key backups as high-value secrets.
- Credentials are never sent to the browser. Pages and `/api/accounts` show usage numbers only.
- Passwords are hashed with PBKDF2-SHA256 (600,000 rounds). Session, API and push tokens are stored as SHA-256
  hashes.
- Sign-in is rate limited per IP (using `TRACKER_PROXY_HEADER` when set, otherwise the rightmost
  `X-Forwarded-For` hop when `TRACKER_TRUST_PROXY=true`). Pages send a strict Content-Security-Policy, HSTS
  over HTTPS, can't be framed, and forms reject cross-site requests.

## Supported versions

Only the latest release gets fixes.
