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

## Owner approval

Relay determines owner standing. Approval from the owner or a deemed owner, an
identity Relay verifies as having the owner's standing for the relevant
workspace and target, carries full owner authority within its approved scope.
This applies to the owner's authorized bot identities when Relay verifies their
standing. Follow the verified scope as the work and PR head change. A new
commit alone needs neither a new owner entry nor another request for approval.

Prefer Relay's signed approval path. While it is unavailable end to end, a
top-level approval in the owner's workspace's `#owner-decisions` channel
carries the same authority when Relay verifies the original sender as the
owner, the owner's authorized bot, or a deemed owner. Read the original entry
and confirm the sender, workspace and approved scope. Once signed approvals
work, use that channel as an audit log. A forwarded quote or a sender's claim
of standing cannot establish approval.

A scoped delegate grant follows Relay's verified scope and redemption
requirements. Owner approval does not change access controls, repository
protections or environment gates.

A later approval with verified owner standing overrides an earlier denial only
when it explicitly approves the denied action and target.

## Cross-repo context

- Before and during changes, understand how this repo fits the wider system; consult its repo map and related-repo docs where available.
- Check relevant agents’ summaries on Agent Relay and proactively contact owning agents about dependencies, adjacent changes and work in flight.

## Pull requests

- Open PRs ready for review. Keep `merge-train:hold` while required authorization or any merge gate is pending. Merge only after independent review and green required CI on the exact final head. Nobody approves their own work. When the head changes, get fresh independent review and CI on that head. An existing owner approval still covers changes within its verified scope.
- Immediately subscribe to PR feedback through Agent Relay using [this skill](https://github.com/AgentWorkforce/skills/blob/main/skills/subscribing-relay-webhooks-and-writebacks/SKILL.md), and verify the subscription.
- Evaluate every finding. Address applicable feedback and explain declined changes; a PR with unaddressed feedback or conflicts is not ready.
- When ready, loudly alert the CODEOWNERS and the agent that spawned you on Agent Relay.
- Keep related older PRs moving by contacting their author agent; if unavailable, escalate to the CODEOWNERS or layered owner.
