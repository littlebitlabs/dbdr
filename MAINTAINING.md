# Maintaining dbdr

Notes for people with admin rights on `littlebitlabs/dbdr`. Contributors
want [CONTRIBUTING.md](CONTRIBUTING.md) instead.

## Repository rulesets

The rulesets live as JSON in [`.github/rulesets/`](.github/rulesets/), so
changes to them are reviewed like code. GitHub doesn't read these files
by itself: apply them by hand, then re-apply after editing one.

| File | Applies to | Rules | Bypass |
|---|---|---|---|
| `main.json` | the default branch | no deletion, no force-push, linear history, CI checks `vet, test, build`, `integration (shop fixture round trips)`, `integration (PostgreSQL 18 with pgvector)`, `integration (ClickHouse 24.8)` and `govulncheck` must have passed on the commit | none |
| `dev.json` | `dev` | no deletion, no force-push | none |
| `tags-immutable.json` | `refs/tags/v*` | no deletion, no update, no force-push | none |
| `tags-create.json` | `refs/tags/v*` | creation blocked | repository admins |

Together, these mean:

- **`main` only moves forward**, and only to a commit that already
  passed CI. The normal flow is to push to `dev`, let CI pass, then
  `git push origin dev:main`. A push before CI finishes is refused, so
  wait and retry.
- **Only admins can create a release tag, and nobody can move or delete
  one.** A published release can't be swapped out under its tag. A
  mistaken tag can only be removed by an admin disabling
  `tags-immutable` first, and that shows up in the ruleset history.
- **History rewrites on `main` or `dev` are no longer possible** without
  disabling a ruleset, deliberately.

### Applying them

From the repository root, with `gh` logged in as an admin:

```sh
for f in .github/rulesets/*.json; do
  gh api -X POST repos/littlebitlabs/dbdr/rulesets --input "$f" --jq '"\(.id) \(.name)"'
done
```

Or in the web UI: **Settings → Rules → Rulesets → New ruleset → Import a
ruleset**, once per file.

To update one later, find its id with
`gh api repos/littlebitlabs/dbdr/rulesets --jq '.[] | "\(.id) \(.name)"'`,
then run `gh api -X PUT repos/littlebitlabs/dbdr/rulesets/<id> --input <file>`.

### Checking they're active

This is a read-only check that changes nothing:

```sh
gh api repos/littlebitlabs/dbdr/rules/branches/main --jq '.[].type'
gh api repos/littlebitlabs/dbdr/rules/branches/dev  --jq '.[].type'
```

`main` should list `deletion`, `non_fast_forward`,
`required_linear_history` and `required_status_checks`. `dev` should list
`deletion` and `non_fast_forward`. **Settings → Rules → Insights** shows
every push the rules evaluated, and whether it passed.

Don't test the tag rules by pushing a throwaway `v*` tag: nobody can
delete it afterwards.

## Repository settings checklist

These are settings, not files, so set them in the web UI once:

- **Security → Private vulnerability reporting: on.** SECURITY.md sends
  reporters there, and the link fails while it's off.
- **Security → Dependabot alerts and security updates: on.** The
  version-update PRs come from `.github/dependabot.yml`. Alerts are a
  separate switch.
- **Security → Code scanning → CodeQL: default setup.** It's free on
  public repositories and needs no workflow file.
- **Security → Secret scanning and push protection: on.**
- **General → Releases → Immutable releases: on.** A published
  release's assets can then never be replaced.
- **General → Pull Requests:** allow squash merging only, and turn on
  "Automatically delete head branches".
- **General → Features:** turn Discussions on if you want questions out
  of the issue tracker. The issue forms already point people to the
  book.
- **Actions → General → Workflow permissions:** read repository contents
  only. The release workflow asks for write access itself, only in its
  publish job.

## Cutting a release

See "Releasing" in the [README](README.md#releasing). In short: tag a
commit that's on `main` with `v<major>.<minor>.<super-minor>`, then push
the tag. The release workflow checks the tag, runs CI, builds, signs and
publishes. Check the result with `gh attestation verify` on one or more
assets.

## Regular upkeep

- **Weekly:** merge or close the Dependabot PRs on `dev`. CI runs on each
  one.
- **Monthly:** compare the `toolchain` line in `go.mod` with the newest
  release at <https://go.dev/dl/?mode=json>. Dependabot doesn't update
  it. Never release from a Go that's no longer supported. Only the two
  newest major releases are.
- **On every release:** nothing by hand for known vulnerabilities. The
  `govulncheck` job must pass before `main` moves, and the release
  workflow runs the full CI again (see [bug 0009](docs/bugs/README.md)).
- **Issues:** label new ones within a few days. `good first issue` is
  for small, well-described tasks, and many of the book's exercises
  qualify.
