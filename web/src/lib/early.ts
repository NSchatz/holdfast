// The first view's read, started before that view may be shown. The page asks for its data
// alongside the API surface, so a slow link pays for one round trip and not two; the view
// is still not shown until the surface has answered (docs/design/web-ui.md#views).

import type { ApiResult } from "./api";

export interface EarlyAnswer<T> {
  result: ApiResult<T>;
  /** When the answer arrived, in milliseconds: the view states this and not when it was shown. */
  at: number;
}

export interface EarlyRead<T> {
  /** Read with `token`, abandoning an earlier read made with another one. */
  start(token: string): void;
  /**
   * The read made with `token`, once; undefined where there is none. `signal` abandons it,
   * as it would a read the view had started itself.
   */
  take(token: string, signal: AbortSignal): Promise<EarlyAnswer<T>> | undefined;
  /** Abandon the read. */
  drop(): void;
}

export function createEarlyRead<T>(
  load: (token: string, signal: AbortSignal) => Promise<ApiResult<T>>,
  clock: () => number = () => Date.now(),
): EarlyRead<T> {
  let held: { token: string; controller: AbortController; answer: Promise<EarlyAnswer<T>> } | undefined;

  const drop = () => {
    held?.controller.abort();
    held = undefined;
  };

  return {
    start(token) {
      drop();
      const controller = new AbortController();
      const answer = load(token, controller.signal).then((result) => ({ result, at: clock() }));
      held = { token, controller, answer };
    },
    take(token, signal) {
      if (held?.token !== token) {
        drop();
        return undefined;
      }
      const { controller, answer } = held;
      held = undefined;
      signal.addEventListener("abort", () => {
        controller.abort();
      });
      return answer;
    },
    drop,
  };
}
