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
