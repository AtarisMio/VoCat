import { expect, test, type Page } from "@playwright/test";
import config from "../playwright.config";

test.use({ launchOptions: {
  args: [
    ...(config.use?.launchOptions?.args ?? []),
    "--use-fake-device-for-media-stream",
    "--use-fake-ui-for-media-stream",
  ],
} });

const caller = "+430123456";
const voiceCallId = "7";

type PhoneState = {
  phase: "idle" | "ringing" | "active" | "ended";
  polls: number;
  answerRequests: unknown[];
  hangupRequests: unknown[];
};

async function prepareIncoming(page: Page, secure = true) {
  await page.addInitScript((allowAudio) => {
    localStorage.setItem("vocat_disclaimer_agreed_at", String(Date.now()));
    if (!allowAudio) Object.defineProperty(window, "isSecureContext", { value: false });
  }, secure);
  const state: PhoneState = { phase: "idle", polls: 0, answerRequests: [], hangupRequests: [] };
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
      state.polls++;
      data = {
        transport: "cellular", browser_audio_available: true,
        calls: [
          { index: 4, direction: 1, state: 4, mode: 1, number: "1234" },
          ...(state.phase === "ringing" || state.phase === "active" ? [{
            index: 7, direction: 1, state: state.phase === "active" ? 0 : 4, mode: 0, number: caller,
          }] : []),
        ],
      };
    } else if (path === "/api/devices/ec20/calls/answer") {
      state.answerRequests.push(request.postDataJSON());
      expect(request.method()).toBe("POST");
      expect(request.headers()["x-csrf-token"]).toBe("test-csrf");
      state.phase = "active";
      data = { accepted: true, call_id: voiceCallId, transport: "cellular" };
    } else if (path === "/api/devices/ec20/calls/hangup") {
      state.hangupRequests.push(request.postDataJSON());
      state.phase = "ended";
      data = { accepted: true };
    }
    await route.fulfill({ json: { data } });
  });
  return state;
}

test("answers the incoming voice call and attaches browser audio to that call", async ({ page }) => {
  await page.context().grantPermissions(["microphone"]);
  const state = await prepareIncoming(page);
  let frameSize: number | undefined;
  await page.routeWebSocket(`**/api/devices/ec20/calls/media?call_id=${voiceCallId}`, (socket) => {
    socket.onMessage((message) => {
      if (Buffer.isBuffer(message)) {
        frameSize = message.length;
        if (message.length === 320) socket.send(Buffer.alloc(320));
      }
    });
  });

  await page.goto("/phone");
  await expect(page.getByRole("heading", { name: "电话", exact: true })).toBeVisible();
  await expect.poll(() => state.polls).toBeGreaterThan(0);
  const answer = page.getByRole("button", { name: "接听", exact: true });
  await expect(answer).toHaveCount(0);

  state.phase = "ringing";
  await expect(page.getByText(caller, { exact: true })).toBeVisible();
  await answer.click();
  await expect.poll(() => state.answerRequests).toEqual([{
    call_id: voiceCallId, transport: "cellular", require_browser_audio: true,
  }]);
  await expect(page.getByText("音频已连接", { exact: true })).toBeVisible();
  await expect.poll(() => frameSize).toBe(320);

  await page.getByRole("button", { name: "挂断", exact: true }).click();
  await expect.poll(() => state.hangupRequests).toEqual([{
    call_id: voiceCallId, transport: "cellular",
  }]);
  await expect(page.getByText("通话结束", { exact: true })).toBeVisible();
});

test("shows the incoming caller with Answer disabled when browser audio is insecure", async ({ page }) => {
  const state = await prepareIncoming(page, false);
  state.phase = "ringing";
  await page.goto("/phone");
  await expect(page.getByText(caller, { exact: true })).toBeVisible();
  await expect(page.getByRole("button", { name: "接听", exact: true })).toBeDisabled();
  await expect(page.getByText(/网页音频需要 HTTPS 或 localhost/)).toBeVisible();
  expect(state.answerRequests).toHaveLength(0);
});
