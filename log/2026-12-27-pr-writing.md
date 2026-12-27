## 2026-12-27 - Use de-sw-prs for pull requests

### Session
- Partner: Edede Oiwoh

### Context
- The repository had conventions for commits and session logs, but no
  guidance for writing pull requests.

### Decisions
- Refer to the installed skills by name. Keep a short fallback in the
  repository for contributors who don't have them.
- Apply the repository's `type: [area] summary` convention to PR titles
  and preserve the full titles in stack links.

### Changes
- `AGENTS.md` directs PR authors and reviewers to `de-sw-prs` for titles,
  descriptions and stack navigation, including its `de-writing` guidance
  and independent review process.

### Verification
- Confirmed both skills and their PR writing references are readable.
  Checked local links in `AGENTS.md` and ran `git diff --cached --check`.
