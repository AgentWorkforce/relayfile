# Contributing

Thanks for your interest in Relayfile. Bug reports, fixes and improvements
are welcome.

## Before you start

- **Security issues:** do not open a public issue. Follow [SECURITY.md](SECURITY.md).
- **Bugs:** open an issue with the version or commit, what you expected, what
  happened, and the smallest reproduction you can manage. Remove credentials,
  tokens and personal data from logs before you paste them.
- **Larger changes:** open an issue first to discuss the approach, so your work
  doesn't conflict with something already in progress.

## Development

```sh
# Go server and CLI
make build
make test

# TypeScript packages
npm ci
npm run build --workspace=packages/core
npm run typecheck
npm test
```

Every directory with a `package-lock.json` has an `.npmrc` that sets
`ignore-scripts=true`. npm therefore runs no install scripts from dependencies,
and also skips our own lifecycle hooks (`prepack`, `prepublishOnly`,
`postinstall` and any `pre*`/`post*` script). Nothing here needs a dependency's
install script. If you add a step that has to run before another, call it
explicitly rather than relying on a hook, and add the same `.npmrc` next to any
new lockfile.

Run these checks before you open a pull request. CI (see `.github/workflows/`)
runs its own set of checks, which can differ slightly from this list; a green
CI run is required before merge.

## Pull requests

- Branch from `main` and keep each pull request focused on one change.
- Add or update tests for behaviour you change.
- Use short, conventional commit messages (`fix: ...`, `feat: ...`, `docs: ...`).
- Describe what changed and why, and how you tested it.
- Never commit secrets, credentials, real customer data or production
  identifiers, including in tests and fixtures. Use obviously fake values.
- Fork pull request CI runs without repository secrets. Steps that need a
  secret, such as the provider-backed LLM evals, are skipped on forks but run
  on same-repository pull requests. Publishing runs only when a maintainer
  starts it.

A maintainer reviews every pull request. We may ask for changes, or decline a
change that doesn't fit the project's direction.

## License

By contributing, you agree that your contributions are licensed under the
[Apache License 2.0](LICENSE), the license of this repository.
