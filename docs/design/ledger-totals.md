# The whole-ledger figures

Why a figure holdfast could not read is reported as nothing rather than as zero, and when
the figures are read again. This document is the single home of both arguments: the [design index](README.md) names each rule and links
here rather than restating it. Which responses carry which figure, what each one
is computed over and what its envelope means is the reference in
[docs/api-reference.md](../api-reference.md).

## An unreadable figure, and why it is not a zero

<a id="null-is-not-zero"></a>

**An unreadable figure is reported as an explicit null and never as 0.** A capped
response says what it was capped against, and when that total could not be read
`available` is `false` and `count` is null.

A zero would claim the ledger is empty beside rows the caller can already see. It
is not a cautious answer, it is a confident wrong one: nothing in the response
distinguishes it from a real count of zero, so a client renders "0 jobs" over a
table of jobs and an operator reads a working library as an idle one. The same
rule holds wherever a figure is derived rather than counted - a VMAF of 0.0 is a
destroyed frame, not a missing measurement, and an absent size would invent a 100%
reclaim - so an unrecorded value is excluded and reported, never folded in as a
zero.

The rows still ship. One unreadable figure never suppresses the rest of the
response: the summary, the queue rows and the history rows are all returned, the
SSE broadcast still fires, and that one figure ships marked unavailable
and shows no number in its place while the rest of the page renders. One
unreadable figure never costs an operator the records.

## When the figures are read again

<a id="refresh"></a>

**Expired figures are answered at once with their true age, and read again behind the
answer. At 60 seconds old they are not: the reader waits for new ones.** Every figure
over the whole ledger costs what the library costs, so each is cached and read at most
once every 30 seconds, and only when somebody asks: nothing refreshes on a timer, so a
server nobody is looking at reads nothing.

- **One refresh at a time**, over both cached sets (the aggregates with the two row totals,
  and the per-root figures). Every reader that arrives while it runs shares it.
- **Why the reader does not wait.** The request that found the figures expired used to read
  them itself, so one request in every 30 seconds paid for all of them. The figures it is
  given instead are the ones a request a moment earlier was given, with an age that says so.
- **Why there is a maximum age, and why it is 60 seconds.** Without one, a client that comes
  back after an hour is shown the last hour's library. Two intervals is the smallest bound
  that keeps a steady client from ever waiting: the figures come due at 30 seconds, and it
  has a whole further interval to ask again in. The first read after a start waits for the
  same reason: there is nothing to show.
- **A refresh that fails keeps the figures and their real age**, is logged, and has spent its
  interval. Past the maximum age a request therefore waits for one attempt per interval, and
  between attempts is served figures that say they are older than a minute.
- **An event stream** gets a frame when a refresh behind one of its frames lands, because the
  next engine event may be hours away. A frame that carries nothing but encode progress starts
  no refresh and waits for none: no row moved, so there is nothing new to read.
- **A refresh belongs to the server and not to the request that started it.** A client that
  hangs up does not end it; shutdown does, and waits for it before the ledger is closed.
