# Design rationale

The index of the design rules: each rule named once, linked to the anchored document that
holds its argument.

One argument, one home, each anchored and each named here by its rule only - the
reasoning lives in the document, not in this index.

- **No source is mutated until a replacement has passed every gate** -
  [`docs/design/swap.md`](swap.md#swap-invariant).
- **An output replaces its source only when it carries the source's chapter table, and a source's own malformed table reproduced exactly passes** -
  [`docs/design/swap.md`](swap.md#chapter-parity).
- **An output replaces its source only when its video is presented at the source's times, frame for frame, within one tick of the coarser time base** -
  [`docs/design/swap.md`](swap.md#timing-parity).
- **An output replaces its source only when every audio and subtitle track the job copied is the source's own, packet for packet, or by what it holds where a muxer rewrites the packets** -
  [`docs/design/swap.md`](swap.md#copied-tracks).
- **An output replaces its source only when it decodes from a cold start at its keyframes and segment by segment, the way players and media servers start it; that proves one decoder starts it, not that every client plays it** -
  [`docs/design/swap.md`](swap.md#playability).
- **The quality gate bounds the worst frame, not only the average** -
  [`docs/design/quality-gate.md`](quality-gate.md#vmaf-pooling).
- **An unreadable figure is reported as null, never as a zero** -
  [`docs/design/ledger-totals.md`](ledger-totals.md#null-is-not-zero).
- **Expired whole-ledger figures are answered at once with their true age and read again behind the
  answer; past a stated maximum age the reader waits** -
  [`docs/design/ledger-totals.md`](ledger-totals.md#refresh).
- **Every job's encode is declared once, and the command line and every gate read that one
  plan** - [`docs/design/encode-plan.md`](encode-plan.md#encode-plan).
- **An output replaces its source only when it carries the bit depth, chroma, colour tags and
  HDR10 metadata its plan declares** - [`docs/design/encode-plan.md`](encode-plan.md#fidelity).
- **Every re-encode carries each source frame at its own time, on the source's own time base** -
  [`docs/design/encode-plan.md`](encode-plan.md#timestamps).
- **libx265 is told about GOPs only where a root sets `x265_open_gop`; unset passes nothing** -
  [`docs/design/encode-plan.md`](encode-plan.md#gop).
- **A plan that declares closed GOPs holds its output to them: no RASL picture, and every keyframe an
  IDR or BLA picture** - [`docs/design/encode-plan.md`](encode-plan.md#closed-gop).
- **An 8-bit source is encoded at 10 bits unless its root says `keep_bit_depth: true`, and no
  setting plans a source shallower than it is** - [`docs/design/encode-plan.md`](encode-plan.md#bit-depth).
- **A hardware encoder runs only after a real encode through a job's own command line came out
  faithful at each bit depth** - [`docs/design/hardware.md`](hardware.md#probe).
- **A job whose hardware is missing or fails is encoded by nothing else unless its root says
  `hw_fallback: software`** - [`docs/design/hardware.md`](hardware.md#fallback).
- **A hardware decode hands the filters, the encoder and every gate the frames a software decode
  would** - [`docs/design/hardware.md`](hardware.md#decode).
- **An audio track is re-encoded only on request, only from a lossless codec, into a layout the
  codec carries as declared** - [`docs/design/audio.md`](audio.md#reencode).
- **Loudness runs in two passes to EBU R 128, resampled to the declared rate, its mode read from the
  encoder's report** - [`docs/design/audio.md`](audio.md#loudness).
- **A transformed audio track replaces nothing until its length, layout, rate and loudness match its
  plan and every audio stream decodes** - [`docs/design/audio.md`](audio.md#audio-gates).
- **A subtitle sidecar is published only after the swap commits and its parse-back gate passes, and never over an existing file** - [`docs/design/subtitles.md`](subtitles.md#sidecars).
- **A picture is cropped only where spread samples agree on its bars and the area removed is black on every frame; a Dolby Vision picture only to its RPU's own active area, zeroed and gated** - [`docs/design/crop.md`](crop.md#crop).
- **Dynamic HDR is carried only through libx265, and its output replaces the source only when its DOVI record and every frame's RPU and HDR10+ match its plan** - [`docs/design/dynamic-hdr.md`](dynamic-hdr.md#dynamic-hdr).
- **The queue decides only the order files are offered in: priority, then the declared order, never which files** - [`docs/design/queue-order.md`](queue-order.md#queue-order).
- **The health sweep reads every source and reports; it never moves, renames, deletes or repairs a file** - [`docs/design/health-sweep.md`](health-sweep.md#health-sweep).
- **A media server is told about a swap only after it has committed, once, by directory; and a file being played is held, which only ever delays** - [`docs/design/media-clients.md`](media-clients.md#media-clients).
- **A swapped file is tied to what later happened when people played it; several sessions ending at the same point well before the end are reported as a suspected stall, and nothing is acted on; with `undo_retain_until_played` the evidence can only hold a retained original past its window, never release one earlier** - [`docs/design/playback-evidence.md`](playback-evidence.md#playback-evidence).
- **A node's output is only ever a candidate: it lands in a working file the server named, on a live lease at the current epoch, with the declared length and digest, and the server's own gates and rename decide** - [`docs/design/nodes.md`](nodes.md#leases).
- **A worker speaks to its server over TLS or to loopback; plain HTTP to any other host is refused unless the operator wrote `worker_insecure_http: true`, which is logged at every start; and a node's source is streamed only on a live lease, with its sha-256 compared on the server before any gate** - [`docs/design/nodes.md`](nodes.md#transport).
- **The web UI is built by one pinned toolchain, embedded in the binary, and served at `/` only to a request that asks for HTML; every root response carries the source offer; its token lives in a variable of the running page and nowhere else** - [`docs/design/web-ui.md`](web-ui.md#embed), [`#token`](web-ui.md#token).
- **A body is compressed only where a handler hands it over whole, never the event stream, a node's transfer or a refusal, and only the ungated surface document is answered `304`** - [`docs/design/web-ui.md`](web-ui.md#transfer).
- **An arr's webhook is authenticated by a credential that can only queue; both Sonarr Download shapes and Radarr's are read; each file goes through the targeted scan; an unrecognised shape queues nothing** - [`docs/design/media-clients.md`](media-clients.md#webhook-intake).
