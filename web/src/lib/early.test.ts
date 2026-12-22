import { describe, expect, it } from "vitest";

import type { ApiResult } from "./api";
import { createEarlyRead } from "./early";
import { deferred } from "../test-helpers";

function reads() {
  const made: { token: string; signal: AbortSignal; resolve: (v: ApiResult<string>) => void }[] = [];
  let now = 1000;
  const early = createEarlyRead<string>(
    (token, signal) => {
      const { promise, resolve } = deferred<ApiResult<string>>();
      made.push({ token, signal, resolve });
      return promise;
    },
    () => now,
  );
  return { early, made, at: (t: number) => (now = t) };
}

const signal = () => new AbortController().signal;

describe("the early read", () => {
  it("is handed over once, with the time its answer arrived and not the time it was taken", async () => {
    const { early, made, at } = reads();
    early.start("");
    at(5000);
    made[0]?.resolve({ kind: "ok", value: "a" });
    await Promise.resolve();
    at(60000);
    expect(await early.take("", signal())).toEqual({ result: { kind: "ok", value: "a" }, at: 5000 });
    expect(early.take("", signal())).toBeUndefined();
    expect(made).toHaveLength(1);
    expect(made[0]?.signal.aborted).toBe(false);
  });

  it("is made again, and the first abandoned, when the token changes", () => {
    const { early, made } = reads();
    early.start("");
    early.start("tok-synthetic");
    expect(made.map((r) => [r.token, r.signal.aborted])).toEqual([
      ["", true],
      ["tok-synthetic", false],
    ]);
  });

  it("is not handed to a view that holds another token", () => {
    const { early, made } = reads();
    early.start("");
    expect(early.take("tok-synthetic", signal())).toBeUndefined();
    expect(made[0]?.signal.aborted).toBe(true);
    expect(early.take("", signal())).toBeUndefined();
  });

  it("is abandoned when dropped, and when the view that took it goes", () => {
    const { early, made } = reads();
    early.start("");
    early.drop();
    expect(made[0]?.signal.aborted).toBe(true);
    early.start("");
    const view = new AbortController();
    void early.take("", view.signal);
    early.drop();
    expect(made[1]?.signal.aborted).toBe(false);
    view.abort();
    expect(made[1]?.signal.aborted).toBe(true);
  });
});
