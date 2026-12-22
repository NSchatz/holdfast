import { fireEvent, render, screen } from "@testing-library/svelte";
import { describe, expect, it } from "vitest";

import App from "./App.svelte";
import { loadSurface, type ApiResult, type SurfaceDocument } from "./lib/api";
import { deferred, fakeFetch, json, plain } from "./test-helpers";

const surface: SurfaceDocument = {
  schema: "holdfast.http-surface",
  schema_version: "1",
  holdfast_version: "v9.9.9",
  endpoints: [
    { method: "GET", path: "/" },
    { method: "GET", path: "/api/summary" },
    { method: "POST", path: "/api/pause" },
  ],
};

const answering = (result: ApiResult<SurfaceDocument>) => () => Promise.resolve(result);

describe("App", () => {
  it("says it is asking before the server has answered", () => {
    render(App, { load: () => new Promise<ApiResult<SurfaceDocument>>(() => {}) });
    expect(screen.getByRole("status").textContent).toContain("Asking the server");
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("names the build that answered and counts its endpoints", async () => {
    render(App, { load: answering({ kind: "ok", value: surface }) });
    const status = await screen.findByText(/Reachable/);
    expect(status.textContent).toContain("3 endpoints");
    expect(status.textContent).toContain("surface version 1");
    expect(screen.getByText("v9.9.9")).toBeTruthy();
  });

  it("states a refusal as an alert, with the status and the server's sentence", async () => {
    render(App, { load: answering({ kind: "refused", status: 401, message: "read token required" }) });
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("401");
    expect(alert.textContent).toContain("read token required");
    expect(screen.queryByText(/Reachable/)).toBeNull();
  });

  it("states an unreachable API as an alert and shows no version", async () => {
    render(App, { load: answering({ kind: "unreachable", message: "network down" }) });
    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toContain("not reachable");
    expect(alert.textContent).toContain("network down");
    expect(screen.queryByText("v9.9.9")).toBeNull();
  });
});

describe("the first view's read", () => {
  const summary = () => json({ summary: { done: 41 }, paused: false, scanning: false });
  const heading = () => screen.queryByRole("heading", { name: "Summary and savings" });

  it("is asked for alongside the surface, and nothing of it is shown until the surface has answered", async () => {
    const slow = deferred<Response>();
    const { fetch, calls } = fakeFetch((call) => (call.path === "/api/schema" ? slow.promise : summary()));
    render(App, { load: () => loadSurface({ fetch }), fetch, intervalMs: 0 });
    expect(calls.map((c) => c.path)).toEqual(["/api/schema", "/api/summary"]);
    // Long enough for the summary to have been answered and read.
    await new Promise((r) => setTimeout(r, 20));
    expect(heading()).toBeNull();
    expect(document.body.textContent).not.toContain("41");
    expect(screen.queryByRole("navigation")).toBeNull();

    slow.resolve(json(surface));
    await screen.findByText(/^Read at /);
    expect(heading()).not.toBeNull();
    expect(document.body.textContent).toContain("41");
    // The one read made early is the one shown: it was not made a second time.
    expect(calls).toHaveLength(2);
  });

  it("is abandoned and not shown when the surface is refused", async () => {
    const slow = deferred<ApiResult<SurfaceDocument>>();
    const { fetch, calls } = fakeFetch(summary);
    render(App, { load: () => slow.promise, fetch, intervalMs: 0 });
    expect(calls).toHaveLength(1);
    slow.resolve({ kind: "refused", status: 500, message: "no surface" });
    expect((await screen.findByRole("alert")).textContent).toContain("no surface");
    expect(calls[0]?.signal?.aborted).toBe(true);
    expect(heading()).toBeNull();
    expect(document.body.textContent).not.toContain("41");
  });

  it("shows its own refusal in the view, as a read made after the surface would", async () => {
    const { fetch, calls } = fakeFetch(() => plain("unauthorized", 401));
    render(App, { load: answering({ kind: "ok", value: surface }), fetch, intervalMs: 0 });
    expect((await screen.findByRole("alert")).textContent).toContain("401");
    expect(calls).toHaveLength(1);
  });

  it("is made again with a token entered while the surface is awaited", async () => {
    const slow = deferred<ApiResult<SurfaceDocument>>();
    const { fetch, calls } = fakeFetch((call) =>
      call.headers["Authorization"] === "Bearer tok-synthetic" ? summary() : plain("unauthorized", 401),
    );
    render(App, { load: () => slow.promise, fetch, intervalMs: 0 });
    await fireEvent.input(screen.getByLabelText("Token"), { target: { value: "tok-synthetic" } });
    await fireEvent.click(screen.getByRole("button", { name: "Use token" }));
    expect(calls.map((c) => c.signal?.aborted)).toEqual([true, false]);
    slow.resolve({ kind: "ok", value: surface });
    await screen.findByText(/^Read at /);
    expect(screen.queryByRole("alert")).toBeNull();
    expect(calls).toHaveLength(2);
  });
});
