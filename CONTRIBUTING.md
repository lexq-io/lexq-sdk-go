# Contributing

These rules cover every change to this repository. What the package must do is in the LexQ
SDK specification, copied into [spec/SPEC.md](spec/SPEC.md), and how it does that in Go is in
[CONTRACT.md](CONTRACT.md). The repository holds the client, its contract tests, and
`contract.go`, which `go generate` writes from `spec/values.json`.

- No test calls LexQ, and a test that needs a server uses a fake one. A change to how a call
  is sent or read also gets one real call against a live tenant before it lands. Outputs
  pasted into the README or comments come from a real run, and the pull request says which
  run.
- Sanitize pasted output. API keys, tenant IDs, user IDs, and personal data become
  placeholders. Apart from those, decision payloads stay exactly as they came back.
- Apart from `Data`, the fields of `Decision` are only those LexQ sends, taken from the
  Execution API reference and a real response. What the client's own result adds is in
  [Returning a decision](spec/SPEC.md#returning-a-decision).
- `spec/` holds `SPEC.md` and `values.json`, unchanged copies of one version of the
  specification, and `spec.lock`, which records that version and the SHA-256 of each copy.
  Never edit these files by hand. To report a problem in the specification, open an issue in
  this repository. Maintainers replace the three files together when the package moves to
  another version of the specification, in one pull request that also names that version in
  `CONTRACT.md` and either changes the code and the tests to match or lists in `CONTRACT.md`
  what the code does not do yet. The tests fail when `spec/` does not hold exactly the three
  files, when one of them is not a regular file, when a copy's SHA-256 differs from the lock,
  or when `CONTRACT.md` names a version other than the lock's, names the lock's more than
  once, or leaves it out. Any string written like `v1.2.3` counts as a version, even one
  meant as a tag of this package.
- `spec/values.json` holds the LexQ enums and constants the specification uses, the error
  codes it names, and the defaults. From it, `internal/generatecontract` writes every default
  and the LexQ constants the command lists into `contract.go`, and the tests fail when that
  file is not what the command writes. Never edit that file by hand. When a new version of the
  specification adds a default, the command and the tests fail until the command lists it. The
  tests also fail when the README or a doc comment that states one of these values differs from
  `spec/values.json`.
- The package uses only Go's standard library. Add a runtime dependency only with a reason in
  the pull request. Every dependency ships into every customer's server, and Go builds one
  version of each module into a program, so the version a customer's application already
  requires can replace the one this package was tested with.
- Errors and logging follow [Errors](spec/SPEC.md#errors) in the specification.
- Release only from a tag. Raise `version` in `doc.go` and in the README's `go get` line
  inside the pull request, where a reviewer sees them beside the change that justifies them. A
  test fails when the two differ. After the merge, once CI has passed on the commit that the
  merge adds to main, push the matching `v<version>` tag on that commit. The tag itself is the
  release: from then on, `go get` finds the version. The release workflow checks that CI
  passed on the tagged commit, that main holds it, and that the tag names the version in
  `doc.go`. Then it has the Go module proxy fetch the version, and checks that the proxy got
  the tagged commit. The proxy can keep a version after its tag moves or is deleted, so never
  move or reuse a tag. A mistake is fixed only by releasing another version, which can name the
  broken one in a `retract` line of `go.mod`.
- Pick the version number by what breaks. A change is breaking when a call that used to work
  now fails or does something else, or when code that used to compile no longer does. That
  includes removing or renaming an exported name, changing a type or the parameters of a
  function, narrowing the values an argument accepts, and changing a safeguard in a way a
  caller notices. Adding a `Reason` is breaking too, because a `switch` that has no `default`
  ignores it, and so is raising the minimum Go version. Before `1.0.0`, a breaking change
  raises the minor number. From `1.0.0` on, it raises the major, and from `2.0.0` on the
  module path in `go.mod` ends in the major number, such as `/v2`.
- Link only to lexq.io, docs.lexq.io, public repositories, and the pkg.go.dev pages of public
  Go packages.
- Commit messages take the form `type: description`.

Run commands belong in the README, and the oldest supported Go version in `go.mod`.
