import { expect, test } from "@playwright/test";

declare global {
  interface Window {
    microphoneRequests: MediaStreamConstraints[];
    stoppedMicrophoneTracks: number;
  }
}

test("requests microphone permission on demand and closes the permission-check stream", async ({ page }) => {
  await page.addInitScript(() => {
    localStorage.setItem("vocat_disclaimer_agreed_at", String(Date.now()));
    window.microphoneRequests = [];
    window.stoppedMicrophoneTracks = 0;
    Object.defineProperty(navigator.mediaDevices, "getUserMedia", {
      configurable: true,
      value: async (constraints: MediaStreamConstraints) => {
        window.microphoneRequests.push(constraints);
        return { getTracks: () => [
          { stop: () => { window.stoppedMicrophoneTracks++; } },
        ] };
      },
    });
  });
  const callMutations: string[] = [];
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
      data = { transport: "cellular", browser_audio_available: true, calls: [] };
    }
    if (/^\/api\/devices\/[^/]+\/calls\//.test(path) && request.method() === "POST") {
      callMutations.push(path);
    }
    await route.fulfill({ json: { data } });
  });

  await page.goto("/phone");
  const requestPermission = page.getByRole("button", { name: "请求麦克风权限", exact: true });
  await expect(requestPermission).toBeEnabled();
  expect(await page.evaluate(() => window.microphoneRequests)).toEqual([]);

  await requestPermission.click();
  await expect(page.getByText("麦克风已授权", { exact: true })).toBeVisible();
  const [requests, stopped] = await page.evaluate(() => [
    window.microphoneRequests, window.stoppedMicrophoneTracks,
  ] as const);
  expect(requests).toHaveLength(1);
  expect(requests[0].audio).toBeTruthy();
  expect(requests[0].video).toBeFalsy();
  expect(stopped).toBe(1);
  expect(callMutations).toEqual([]);
});
