import { expect, test } from "@playwright/test";

test("cellular web dialing uses the selected modem and ignores data-only CLCC rows", async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem("vocat_disclaimer_agreed_at", String(Date.now()));
    Object.defineProperty(window, "isSecureContext", { value: false });
  });
  let dialed = false;
  let hungUp = false;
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
      data = { transport: "cellular", browser_audio_available: true, calls: [
        { index: 4, direction: 1, state: 0, mode: 1 },
        ...(dialed && !hungUp ? [{ index: 2, direction: 0, state: 0, mode: 0, number: "+430123456" }] : []),
      ] };
    } else if (path.endsWith("/calls/dial")) {
      expect(request.headers()["x-csrf-token"]).toBe("test-csrf");
      expect(request.postDataJSON()).toEqual({
        number: "+430123456", duration_seconds: 0, transport: "cellular", require_browser_audio: false,
      });
      dialed = true;
      data = { accepted: true, transport: "cellular" };
    } else if (path.endsWith("/calls/hangup")) {
      expect(request.postDataJSON()).toEqual({ call_id: "2", transport: "cellular" });
      hungUp = true;
      data = { accepted: true };
    }
    await route.fulfill({ json: { data } });
  });

  await page.goto("/phone");
  await page.getByRole("textbox", { name: "电话号码" }).fill("+43 0123 456");
  await page.getByRole("button", { name: "仅拨号（网页无音频）" }).click();
  await expect(page.getByText("通话中", { exact: true })).toBeVisible();
  await page.getByRole("button", { name: "挂断", exact: true }).click();
  await expect.poll(() => hungUp).toBe(true);
  await expect(page.getByText("通话结束", { exact: true })).toBeVisible();
});
