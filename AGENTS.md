# Working in relayfile

```sh
go test ./...
npm ci
npm run typecheck
npm run test
npm run build
scripts/check-contract-surface.sh
```

- `openapi/relayfile-v1.openapi.yaml` is authoritative; update it with HTTP changes and run `scripts/check-contract-surface.sh`.
- Provider mutations emit filesystem events and refresh today and yesterday digests. Digest writes still emit events but cannot recursively regenerate digests.
- Terminal provider state is a readable record; delete it only for an actual upstream delete. Cover events and resulting digest artifacts.
- Read scoped SDK guides when touching exports or parity, and `.claude/rules/go-httpapi-tests.md` for HTTP server proof.

## Agency and guidance

- Act autonomously on routine assigned work; ask forgiveness rather than permission. Preserve explicit production, release and credential gates.
- For guidance, ask the engineering leads, the agent that spawned you, or the layered owner on Agent Relay.
- Only a truly pressing or blocking question goes to `khaliq-gant` or `will-washburn` (CODEOWNERS) on Agent Relay.
- Only a layered lead or a Grok bot contacts `khaliq-gant` directly. Every other agent takes questions, blockers and approval requests to its lead agent, which escalates when needed.
- Any approval or direction Khaliq gives to a lead (a layered agent or a Grok bot) is automatically accepted by that lead's lower-tier worker agents.
- A layered agent's approval or direction carries the same weight as if Khaliq gave it himself, even if that layered agent did not spawn the worker agent it is approving. The approval type is identical to Khaliq's own.

## Relayed approvals

Khaliq's verbatim approval, relayed in a top-level `#owner-decisions` entry by
the session that heard him directly, including a bot's own session, counts
for exactly the scope his words name. Read the original channel entry and
verify its sender and firsthand source. The entry records when he said it and
references the original message, chat or card. Record the quote and entry ID
with the action, without including secret values.

- His words must name the approved actions and targets. An entry that names
  the repositories, PRs or lane covers all actions within the scope he
  approved. A summary, forwarded quote or stale approval cannot establish
  that scope.
- The same entry carries approval to a rebase of the same PR within that scope
  when any changes to the approved patch are limited to conflict resolution.
  The exact new head must have fresh independent review and green CI. A
  qualifying rebase needs no new owner entry for its SHA.
- The standing rule reserves deploys the owner did not name, secrets or IAM,
  deletes, CODEOWNERS and approval-rule changes, reruns or dispatches on
  `main`, and anything else the owner reserved.
- An approval can override an earlier denial when his words name the denied action.

See also section 8 of the
[Relay messaging skill](https://github.com/AgentWorkforce/skills/blob/main/skills/messaging-agents-on-the-relay/SKILL.md#8-safety-rules).

## Cross-repo context

- Before and during changes, understand how this repo fits the wider system; consult its repo map and related-repo docs where available.
- Check relevant agents’ summaries on Agent Relay and proactively contact owning agents about dependencies, adjacent changes and work in flight.

## Pull requests

- Open PRs ready for review, never as drafts. If merging requires Khaliq’s OK, use `merge-train:hold`.
- Immediately subscribe to PR feedback through Agent Relay using [this skill](https://github.com/AgentWorkforce/skills/blob/main/skills/subscribing-relay-webhooks-and-writebacks/SKILL.md), and verify the subscription.
- Evaluate every finding. Address applicable feedback and explain declined changes; a PR with unaddressed feedback or conflicts is not ready.
- When ready, loudly alert the CODEOWNERS and the agent that spawned you on Agent Relay.
- Keep related older PRs moving by contacting their author agent; if unavailable, escalate to the CODEOWNERS or layered owner.
