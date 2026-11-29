# Releasing

How an agent prepares a `v<VERSION>` release. The owner publishes it.

1. Open a pull request that sets `VERSION` to the new version; the tag must equal it (`release.yml` checks).
2. After it merges, push a signed tag `v<VERSION>` on that commit. The release workflow builds both archives and opens
   a draft with generated notes.
3. Verify the draft as `verification.md` says (on Windows, the glov claude row from the draft's archive).
4. Write the notes (`gh release edit v<VERSION> --notes-file <file>`), then hand the draft to the owner.

## Release notes

The notes start with an **Upgrade** section that a user can follow without reading the docs:

- The exact commands for macOS and Windows, with the tag named (`gh release download v<VERSION> ...`), or
  `glov host upgrade` when the previous release already has it.
- Whether glov-broker changed. When it did, the elevated `glov host install-broker` step; when it did not, say
  `glov host install` alone is enough. To tell, diff what the broker is built from against the previous tag:

  ```sh
  GOOS=windows GOARCH=amd64 go -C windows list -deps -f '{{.Dir}}' ./cmd/glov-broker | grep "$PWD/" \
    | sed "s#$PWD/##" | xargs git diff --stat v<PREVIOUS> HEAD -- windows/go.mod windows/go.sum
  ```

- `glov vm guest update <vm>` when the Guest Service changed.

Then what changed, from the user's side, not a list of pull request titles.
