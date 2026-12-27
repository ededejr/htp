# Working on htp

Read this file first. Check for a nearer `AGENTS.md` along the path to each
file you change. More specific repository instructions govern their subtree.
Follow the user's task and higher-priority instructions throughout.

Open the [htp router](skills/htp/SKILL.md) by path. Pick one workflow and
read the [shared principles](skills/htp/references/principles.md) once. Run
commands from the repository root. For historical decisions, search recent
files in [log/](log/) and confirm the behavior against the current code.

## Engineering skills

Read and use the relevant skills in `~/.codex/skills` for htp PRs. Open
each applicable `<skill>/SKILL.md` and follow its references.

- Use `de-sw-engineering` before choosing an approach. Trace the change
  from the command to the measurement and its consumer. Read its testing
  guide before changing or reviewing tests.
- Use `de-sw-code-style` and its `references/go.md` when writing or
  reviewing Go. Keep command wiring thin. Make ownership of cancellation,
  cleanup and partial results clear.
- Use `de-sw-code-review` for technical review before handing off a PR.
  Check the full diff against the intended base, follow the skill's
  independent review rounds and verify fixes against the current revision.
  Report the checks you ran and any gaps.

If a skill is unavailable, say which one and follow the repository guidance
below. Keep the htp workflows and before-push checks in either case.

## Where changes belong

`htp` measures HTTP requests. A single invocation runs where the process
starts. Browser rendering, subresources and geographic placement are outside
the core measurement loop.

- [main.go](main.go) delegates to [cmd/root.go](cmd/root.go). Keep Cobra flags,
  output and exit handling in `cmd/`. Direct repeats are sequential. The
  benchmark commands share a concurrent load plan.
- [lib/client.go](lib/client.go) owns what one attempt observed.
  [lib/loadtest.go](lib/loadtest.go) owns scheduling and statistics. Keep
  both reusable without Cobra, provider credentials or a running service.
- The [Dockerfile](Dockerfile) packages the ordinary CLI. The separate
  [Fly example](examples/fly/README.md) owns placement and cleanup. A second
  provider can consume the same JSON Lines interface.

## Making changes

- Start with the observable behavior and its closest test. Fix shared
  semantics at their source. Keep refactors separate from intentional changes
  to units, flags, output or exit behavior.
- Use local HTTP and TLS fixtures for regressions. Run the focused workflow
  checks, then the [before-push checklist](skills/htp/SKILL.md#required-before-push).
  Document CLI behavior in [readme.md](readme.md) and Fly operations in the
  example. Describe any validation gap precisely.
- Keep agent guidance useful as the code moves. Make small, related fixes
  when a workflow is misleading. Propose larger changes with a concrete
  reason and next step.

## Pull requests

Write every PR title in the repository's Conventional Commits format
(`type: [area] summary`), for example `fix: [fly] resolve the Dockerfile path`.
Use lowercase prose and preserve the case of technical names. Keep the
full title, including the type and area, in stack links.

Use the `de-sw-prs` skill when drafting, editing or reviewing PR titles,
descriptions and stack navigation. Follow its `de-writing` guidance and
independent review process.

Check the diff against the intended base. Use these sections for htp PRs
whether or not the skills are installed. Omit empty sections.

- Start with `### summary`. Explain in first person what changed and why.
- Use `### context` when prior behavior, a constraint or a tradeoff helps
  reviewers understand the change. Give that background its own section
  even on small fixes and documentation PRs.
- Use `### tests` whenever you ran checks. Describe what you verified,
  the results and any significant limits. Documentation checks count.
- For stacked PRs, end with `### stack`. Verify the full review order,
  links, merge states and current PR marker against GitHub.

## Commits and session logs

Use Conventional Commits. Prefer `type: [area] summary` with a lowercase
area and summary, preserving case for identifiers, files and product names.
For example, `fix: [trace] preserve the status on a truncated response`.

Every session that changes files adds or updates one Markdown file under
`log/`. Analysis alone needs no entry. Use the local date and a short
lowercase hyphenated slug, as in `log/YYYY-MM-DD-session-slug.md`. Keep
past sessions intact. If work resumes in the same session, rewrite its entry
to tell the whole story. A separate session gets a different slug, even on
the same day or branch.

Use `git config user.name` for the partner, `agent` in CI and `Unknown` if
unavailable. Omit credentials, tokens, private request data and raw captures.

```markdown
## YYYY-MM-DD - Short title

### Session
- Partner: <name>

### Context
- What prompted the work.

### Decisions
- Choices and tradeoffs.

### Changes
- User-visible effects and the files that implement them.

### Verification
- Commands, expected results, actual outcomes and remaining gaps.
```
