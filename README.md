# s3cmd-go

A port of [s3cmd](https://github.com/s3tools/s3cmd) to pure Go: one static
binary, no Python and no cgo. It takes the same commands, options and
`~/.s3cfg` file, prints the same output and returns the same exit codes.

It is based on upstream commit `cee84f9` (version `2.4.0-dev`), which is also
the version it reports.

## Install prebuilt binary

See the [releases page](https://github.com/jc21/s3cmd-go/releases) for binaries.

## Install from source

Go 1.27.5 or newer is needed to build.

```sh
go install github.com/jc21/s3cmd-go/cmd/s3cmd@latest
go build -o s3cmd ./cmd/s3cmd
```

## Configuration

```sh
./s3cmd --configure
./s3cmd ls
```

`s3cmd --help` lists all commands and options. The upstream documentation
applies unchanged. Encryption (`-e`) needs the `gpg` program, as it does
upstream. A `--cache-file` can be shared with the Python version.

## Known quirks kept from upstream

Scripts may depend on these, so they work as they do in the Python version:

- `del -r s3://a s3://b` only handles the first argument.
- `del --max-delete` returns 0 when the limit stops it.
- `--exclude` and `--include` patterns match the end of a name; they are not
  anchored at the start (`foo` also matches `barfoo`).
- `rb --force` of a bucket with objects also needs `--recursive`, and `rb`
  ignores `--dry-run`.
- `fixbucket` only looks at the first page of the listing.
- The `cf*` commands and `setobjectretention` return 1 on success.
- `--follow-symlinks` and `--cache-file` cannot be set in the config file, and
  `enable` in it is reset unless `--enable` is given.
- `sync` to a local directory creates files without stored attributes with the
  default umask, and takes `Last-Modified` as local time.
- Local files whose names are not valid in the current encoding are skipped
  without a message.

## Differences with original s3cmd package

Fixed, because upstream crashes or loses data:

- When `gpg` fails to encrypt, nothing is uploaded; upstream uploads an empty
  file. When it fails to decrypt, `get` returns an error, and
  `--delete-after-fetch` keeps the remote object.
- `-e put -` (encrypting stdin), and getting an encrypted object to stdout, are
  refused.
- `settagging`, `deltagging`, `setnotification` and `delnotification` honour
  `--dry-run`.
- `sync --max-delete` (remote to local), `sync --continue-put`, object names
  with newlines, a single CloudFront invalidation, and non-S3 arguments to
  bucket commands no longer crash.
- Redirects and region changes are given up after 10 rounds instead of being
  followed forever.
- `cfcreate` without `--cf-default-root-object` no longer sets it to "None".
- `cfdelete` of a distribution that is still enabled no longer crashes.
- `cfmodify` refuses distributions with a custom origin.

Changed:

- Secret keys and access tokens are masked in `--debug` output and in error
  reports. Error reports have no stack trace.
- The type of files without a known extension is detected by a Go library
  instead of libmagic. Common types agree, rarer ones may not. Use
  `--mime-type` or `--no-mime-magic` where it matters.
- The wording of some TLS and XML parser errors is different.
- User and group names are only looked up in `/etc/passwd` and `/etc/group`,
  not in LDAP or other directories.
- `--add-destination` runs one s3cmd process per destination instead of
  forking.

## Testing

`go test ./...` runs the unit tests and end-to-end tests against a small
built-in S3 server.

During development the port was also compared with the Python version: the
upstream `run-tests.py` suite and long scripted sessions against MinIO, and a
fake server for ACLs, CloudFront, redirects, retries and broken transfers,
where the HTTP requests of both programs were compared as well.

Not tested: real AWS S3, real CloudFront, and a real `gpg` (a stand-in script
was used). Builds for macOS, Windows and the BSDs compile but have not been
run.

## License

GPL version 2 or later, like the original; see [LICENSE](LICENSE). s3cmd is
copyright TGRMN Software, Sodria SAS and contributors.
