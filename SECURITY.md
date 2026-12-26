# Security

## Reporting a hole

Please do not open a public issue for it.
[Send a private report](https://github.com/NSchatz/holdfast/security/advisories/new) instead: only
the maintainer sees it.

What helps:

- the version (`holdfast version`) and how holdfast runs: image or binary, `run`, `serve` or `worker`
- what somebody could do with it, and what they need for that: a token, a place on the network, a
  file in the library
- the steps that show it

Take out real titles, paths, host names and credentials.

A film that was lost or damaged without anybody attacking is a bug, and a serious one: open a public
[issue](https://github.com/NSchatz/holdfast/issues) for that.

## Which versions get fixes

The newest release. If yours is older, [upgrade](docs/upgrading.md).

## What holdfast means to hold

Each of these is a promise, and a way around one is a hole:

- **A film is replaced only by a file that passed every check** ([docs/design/swap.md](docs/design/swap.md)).
  Nothing in a media file, a request or a worker's answer may change that.
- **A media file is untrusted input.** Its name, its tags and its content must never run a command,
  write outside the folders holdfast was given, or read a file into an answer.
- **Each credential does one thing.** `server_auth_token` controls holdfast. `server_read_token` reads.
  `webhook_token` can only queue a file. `node_token` can only take work and return it.
- **A credential is never shown.** Not in a log, an answer, an error, the ledger or the environment of
  a child process ([docs/secrets.md](docs/secrets.md)).

## What is known and meant that way

- Without `server_read_token` anybody who reaches the port can read the queue and the history, titles
  included. The port listens on this machine only unless you change `server_addr`.
- Without a certificate the server speaks plain HTTP. Put it behind a reverse proxy, or set
  `server_tls_cert` and `server_tls_key`, before it leaves your machine
  ([docs/docker.md](docs/docker.md)).
- Whoever can edit the configuration can run commands as holdfast: that is what a `cmd:` reference is
  ([docs/secrets.md](docs/secrets.md)).

A fault in ffmpeg itself belongs to [FFmpeg](https://ffmpeg.org/security.html). Tell us as well if the
build in the holdfast image has it.
