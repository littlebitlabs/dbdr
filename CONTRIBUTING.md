# Contributing to dbdr

Thanks for helping. This page covers how changes get into `dbdr` and what
a pull request needs before it can merge.

## Before you start

- **Read the book first.** [Volume I, Inside dbdr](https://littlebitlabs.com/docs/dbdr/vol-1)
  explains how the program is put together. Chapter 8 covers testing and
  Chapter 9 adding a backend. The Markdown source is in [`book/`](book/README.md).
- **Open an issue before a large change.** That includes a new flag, a new
  format or a new backend, so we can agree on the shape before you write
  it. Small fixes and documentation changes can go straight to a PR.
- **Security problems go to [SECURITY.md](SECURITY.md)**, never into a
  public issue or PR.

## Setting up

You need Go (a [supported release](https://go.dev/doc/devel/release)) and,
for the integration tests, Docker.

```sh
go build ./...
go vet ./...
go test ./...
make it        # integration round trips against throwaway containers
scripts/ci-local.sh   # everything CI runs, on Linux as on GitHub; before a push
```

`make it` starts ClickHouse and Postgres containers on 127.0.0.1, loads
the book's shop fixture, and dumps and restores it seven ways. Run it
before opening a PR that touches dumping, restoring or type conversion.

## Branches

- **`dev`** is where work lands. Open PRs against `dev`.
- **`main`** only ever fast-forwards from `dev`, after CI passes there.
  Releases are tagged on `main`.

## Fixing a bug

A bug fix comes with two short documents in [`docs/bugs/`](docs/bugs/README.md),
reviewed before the fix:

1. **Research** (`NNNN-<slug>-research.md`): the symptom, the root cause
   with `file:line` evidence, what it affects, and how severe it is.
2. **Design** (`NNNN-<slug>-design.md`): the proposed fix, and how it
   will be tested by automation and by a person.

The fix itself follows once the design is agreed. The input that caused
the bug becomes a new row in the relevant table test, so the history of
what went wrong stays next to the code. The existing entries in
`docs/bugs/` show the format.

## Adding a feature

Work out how it will be tested before you write it: which unit tests, and
whether the integration harness needs a new case. If part of it can't be
tested, say so in the PR rather than leaving it quietly uncovered.

## Pull request checklist

- `go vet ./...`, `go test ./...` and, where relevant, `make it` pass.
- New behaviour is covered by tests in the existing table-driven style.
- The README and the book are updated if flags or behaviour changed.
- No credentials, real data or dump files in the diff. `.gitignore`
  ignores `*.sql`, `*.zip` and `*.gz` for that reason.
- Commits are small and their messages say *why*, not only *what*.

## Licensing

By contributing, you agree that your contribution is licensed under the
project's [BSD 3-Clause License](LICENSE).

## Conduct

Everyone taking part is expected to follow the [Code of Conduct](CODE_OF_CONDUCT.md).
