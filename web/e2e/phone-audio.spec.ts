import { expect, test } from "@playwright/test";
import config from "../playwright.config";

test.use({ launchOptions: {
  args: [
    ...(config.use?.launchOptions?.args ?? []),
    "--use-fake-device-for-media-stream",
    "--use-fake-ui-for-media-stream",
  ],
} });

test("web dialing sends microphone PCM to the exact active cellular call", async ({ page }) => {
  await page.context().grantPermissions(["microphone"]);
  await page.addInitScript(() => localStorage.setItem("vocat_disclaimer_agreed_at", String(Date.now())));
  let dialed = false;
  let frame: number | undefined;

  await page.route("**/api/**", async (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname;
    let data: unknown = {};
    if (path === "/api/auth/session") {
      data = { authenticated: true, username: "admin", role: "Administrator", csrf_token: "test-csrf" };
    } else if (path === "/api/settings/preferences") {
      data = { language: "zh" };
    } else if (path === "/api/devices") {
      data = { devices: [{ id: "ec20", name: "EC20F", running: true, physical_present: true, control_online: true }] };
    } else if (path === "/api/extensions") {
      data = [];
    } else if (path === "/api/devices/ec20/calls") {
      data = {
        transport: "cellular", browser_audio_available: true,
        calls: dialed ? [{ index: 7, direction: 0, state: 0, mode: 0, number: "+430123456" }] : [],
      };
    } else if (path.endsWith("/calls/dial")) {
      expect(request.postDataJSON()).toEqual({
        number: "+430123456", duration_seconds: 0, transport: "cellular", require_browser_audio: true,
      });
      dialed = true;
      data = { accepted: true, transport: "cellular" };
    } else if (path.endsWith("/calls/hangup")) {
      expect(request.postDataJSON()).toEqual({ call_id: "7", transport: "cellular" });
      dialed = false;
      data = { accepted: true };
    }
    await route.fulfill({ json: { data } });
  });

  await page.routeWebSocket("**/api/devices/ec20/calls/media?call_id=7", (socket) => {
    socket.onMessage((message) => {
      if (Buffer.isBuffer(message)) {
        frame = message.length;
        if (message.length === 320) socket.send(Buffer.alloc(320));
      }
    });
  });
  await page.goto("/phone");
  await page.getByRole("textbox", { name: "电话号码" }).fill("+430123456");
  await page.getByRole("button", { name: "拨打电话", exact: true }).click();
  await expect(page.getByText("音频已连接", { exact: true })).toBeVisible();
  await expect.poll(() => frame).toBe(320);
  await page.getByRole("button", { name: "静音", exact: true }).click();
  await expect(page.getByRole("button", { name: "取消静音", exact: true })).toHaveAttribute("aria-pressed", "true");
  await page.getByRole("button", { name: "挂断", exact: true }).click();
  await expect(page.getByText("通话结束", { exact: true })).toBeVisible();
});

test("outgoing service number gets early downlink and only opens its mic on answer", async ({ page }) => {
  await page.context().grantPermissions(["microphone"]);
  await page.addInitScript(() => {
    localStorage.setItem("vocat_disclaimer_agreed_at", String(Date.now()));
    const audio = navigator.mediaDevices.getUserMedia.bind(navigator.mediaDevices);
    navigator.mediaDevices.getUserMedia = async (constraints) => {
      const stream = await audio(constraints);
      Object.defineProperty(window, "testTrack", { value: stream.getAudioTracks()[0] });
      return stream;
    };
  });
  let state = -1;
  let sockets = 0;
  let silentFrames = 0;
  let leaked = false;
  let disconnected = false;
  const isEnabled = () => page.evaluate(() => (window as Window & { testTrack?: MediaStreamTrack }).testTrack?.enabled);
  await page.route("**/api/**", async (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname;
    let data: unknown = {};
    if (path === "/api/auth/session") {
      data = { authenticated: true, username: "admin", role: "Administrator", csrf_token: "test-csrf" };
    } else if (path === "/api/settings/preferences") {
      data = { language: "zh" };
    } else if (path === "/api/devices") {
      data = { devices: [{ id: "ec20", name: "EC20F", running: true, physical_present: true, control_online: true }] };
    } else if (path === "/api/extensions") {
      data = [];
    } else if (path === "/api/devices/ec20/calls") {
      if (disconnected) return route.fulfill({ status: 503, json: { error: { code: "physical_device_missing", message: "设备无法连接" } } });
      data = {
        transport: "cellular", browser_audio_available: true,
        calls: [
          { index: 1, mode: 1, direction: 0, state: 0 },
          ...(state >= 0 ? [{ index: 3, direction: 0, state, mode: 0, number: "+8610000" }] : []),
        ],
      };
    } else if (path.endsWith("/calls/dial")) {
      expect(request.postDataJSON().number).toBe("10000");
      state = 2;
      data = { accepted: true, transport: "cellular" };
    }
    await route.fulfill({ json: { data } });
  });
  await page.routeWebSocket("**/api/devices/ec20/calls/media?call_id=3", (socket) => {
    sockets++;
    socket.onMessage((message) => {
      if (Buffer.isBuffer(message) && state > 0) {
        if (!message.equals(Buffer.alloc(320))) leaked = true;
        silentFrames++;
        socket.send(Buffer.alloc(320));
      }
    });
  });
  await page.goto("/phone");
  await page.getByRole("textbox", { name: "电话号码" }).fill("10000");
  await page.getByRole("button", { name: "拨打电话", exact: true }).click();
  await expect(page.getByText(/正在收听呼叫提示音/)).toBeVisible();
  await expect.poll(() => silentFrames).toBeGreaterThan(0);
  await expect.poll(isEnabled).toBe(false);
  state = 3;
  await expect(page.getByText(/对方振铃/)).toBeVisible();
  expect(leaked).toBe(false);
  expect(await isEnabled()).toBe(false);
  state = 0;
  await expect(page.getByText("音频已连接", { exact: true })).toBeVisible();
  await expect.poll(isEnabled).toBe(true);
  expect(sockets).toBe(1);
  disconnected = true;
  await expect(page.getByText(/正在重新获取通话状态/)).toBeVisible();
  await expect.poll(isEnabled).toBe(false);
  await expect(page.getByText(/网页音频已关闭/)).toBeVisible();
  await expect.poll(() => page.evaluate(() => (window as Window & { testTrack?: MediaStreamTrack }).testTrack?.readyState)).toBe("ended");
  state = -1;
  disconnected = false;
  await expect(page.getByRole("button", { name: "拨打电话", exact: true })).toBeEnabled();
});
