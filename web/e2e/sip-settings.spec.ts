import { expect, test, type Page } from "@playwright/test";
import { readFile } from "node:fs/promises";

async function mockSIPSettings(page: Page, overrides: Record<string, unknown> = {}, devices: { id: string; name: string }[] = []) {
  await page.addInitScript(() => localStorage.setItem("vocat_disclaimer_agreed_at", String(Date.now())));
  let settings = {
    configured: true, account_enabled: true, enabled: true, running: true, registered: true, password_set: true,
    device_id: "usb-modem", listen_ip: "192.168.50.1", lan: "192.168.50.0/24", port: 5061,
    server_name: "sip.example.net", extension: "6001", transport: "tls", srtp: true,
    mtls: true, tls_available: true, mtls_available: true, revision: "current",
    ...overrides,
  };
  const saves: unknown[] = [];
  const responses: Record<string, unknown> = {
    "/api/auth/session": { authenticated: true, username: "admin", role: "Administrator", csrf_token: "mock-csrf" },
    "/api/settings/preferences": { language: "zh" },
    "/api/settings/security": { mode: "internal", allowed_cidrs: [], trust_proxy_headers: false },
    "/api/settings/tokens": { tokens: [] },
    "/api/settings/yak-push/replay": {
      auto_replay: true, preview_body: false, retry_unconfirmed: false, retention_days: 7, per_device_limit: 200,
      poll_seconds: 2, batch_size: 8, pending_count: 0,
    },
    "/api/devices": { devices },
    "/api/extensions": [],
  };
  await page.route("**/api/**", async (route) => {
    const request = route.request();
    const path = new URL(request.url()).pathname;
    if (path === "/api/settings/sso") {
      await route.fulfill({ status: 503, json: { error: { code: "unavailable" } } });
      return;
    }
    const device = devices.find(({ id }) => path.startsWith(`/api/devices/${id}/`));
    if (device) {
      const config = { ...device, device_type: "pcie_ec20_ec25", device_backend: "qmi" };
      responses[`/api/devices/${device.id}/config`] = { config };
      responses[`/api/devices/${device.id}/overview`] = { devices: [{ ...config, healthy: true, physical_present: true, modem: { imei: "000000000000001", iccid: "" } }] };
    }
    if (path === "/api/settings/sip/device") {
      expect(request.method()).toBe("PUT");
      const body = request.postDataJSON();
      saves.push(body);
      const { password: _password, revision: _revision, ...account } = body;
      const extras = (settings as { additional_extensions?: typeof mobile[] }).additional_extensions ?? [];
      const changes = body.device_id === settings.device_id
        ? { account_enabled: body.enabled, extension: body.extension, outbound_enabled: body.outbound_enabled }
        : { additional_extensions: [...extras.filter(row => row.device_id !== body.device_id), { ...account, registered: false, password_set: true }] };
      settings = { ...settings, ...changes, revision: "updated" };
      await route.fulfill({ json: { data: settings } });
      return;
    }
    if (path !== "/api/settings/sip") {
      await route.fulfill({ json: { data: responses[path] ?? {} } });
      return;
    }
    if (request.method() === "PUT") {
      const body = request.postDataJSON();
      saves.push(body);
      if (body.port === 5555) {
        await route.fulfill({ status: 409, json: { error: { code: "sip_port_unavailable" } } });
        return;
      }
      const { password: _password, ...values } = body;
      settings = { ...settings, ...values, revision: "updated", registered: false, running: body.enabled };
    }
    await route.fulfill({ json: { data: settings } });
  });
  const card = page.getByRole("region", { name: /SIP 分机/ });
  const save = card.getByRole("button", { name: "保存 SIP 设置" });
  return { saves, card, save, settings };
}

const devices = [
  { id: "usb-modem", name: "Modem A" }, { id: "usb-2", name: "Modem B" }, { id: "usb-3", name: "Modem C" },
];
const mobile = { device_id: "usb-2", extension: "6002", enabled: true, outbound_enabled: false };
const multi = {
  outbound_enabled: false, additional_extensions: [{ ...mobile, registered: true, password_set: true }],
};

test("shares one listener and edits each extension only on its device", async ({ page }) => {
  const { card, saves } = await mockSIPSettings(page, multi, devices);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/settings");
  await expect(card.getByLabel("监听端口", { exact: true })).toHaveCount(1);
  await expect(card.getByRole("switch", { name: /mTLS/ })).toHaveCount(1);
  await expect(card.getByRole("switch", { name: /SDES-SRTP/ })).toHaveCount(1);
  await expect(card.getByLabel("分机密码")).toHaveCount(0);
  await expect(card.getByText(/TLS 1\.3/)).toBeVisible();
  await expect(card.getByRole("link", { name: /Modem B/ })).toContainText("6002");
  await card.getByRole("link", { name: /Modem C/ }).click();
  await expect(page).toHaveURL(/devices.*device=usb-3.*tab=config/);
  const save = card.getByRole("button", { name: "保存分机设置" });
  await expect(card.getByRole("switch", { name: "允许外拨" })).not.toBeChecked();
  await expect(card.getByLabel("分机密码")).toHaveAttribute("type", "password");
  await card.getByLabel("分机号").fill("6001");
  await save.click();
  await expect(card.getByRole("alert")).toContainText("分机号不能重复");
  await card.getByLabel("分机号").fill("6003");
  await save.click();
  await expect(card.getByRole("alert")).toContainText("请设置分机密码");
  await card.getByLabel("分机密码").fill("short");
  await save.click();
  await expect(card.getByRole("alert")).toContainText("16 至 256 字节");
  expect(saves).toHaveLength(0);
  const secret = "q".repeat(22);
  const account = { device_id: "usb-3", extension: "6003", enabled: true, outbound_enabled: true };
  await card.getByLabel("分机密码").fill(secret);
  await card.getByRole("switch", { name: "允许外拨" }).click();
  await save.click();
  await expect(card.getByText("SIP 设置已应用。")).toBeVisible();
  await expect(card.getByLabel("分机密码")).toHaveValue("");
  await expect(card).not.toContainText(secret);
  expect(await page.evaluate(() => JSON.stringify([sessionStorage, localStorage]))).not.toContain(secret);
  expect(saves[0]).toEqual({ revision: "current", ...account, password: secret });
  await expect(card.getByText(/用户名和认证用户名均填 6003/)).toBeVisible();
  expect(await card.evaluate(node => node.scrollWidth - node.clientWidth)).toBeLessThanOrEqual(1);
  await card.getByRole("switch", { name: "启用分机" }).click();
  await save.click();
  await expect(card.getByText("SIP 设置已应用。")).toBeVisible();
  expect(saves[1]).toEqual({ revision: "updated", ...account, enabled: false, password: "" });
});

test("changes primary credentials independently and permits disabling the primary account", async ({ page }) => {
  const { card, saves } = await mockSIPSettings(page, multi, devices);
  await page.goto("/devices?device=usb-modem&tab=config");
  const save = card.getByRole("button", { name: "保存分机设置" });
  await expect(card.getByLabel("分机号")).toHaveValue("6001");
  await card.getByLabel("分机号").fill("6010");
  await save.click();
  await expect(card.getByRole("alert")).toContainText("请设置分机密码");
  await card.getByLabel("分机密码").fill("a".repeat(24));
  await card.getByRole("switch", { name: "启用分机" }).click();
  await save.click();
  await expect(card.getByText("SIP 设置已应用。")).toBeVisible();
  expect(saves[0]).toEqual({ revision: "current", device_id: "usb-modem", extension: "6010",
    enabled: false, outbound_enabled: false, password: "a".repeat(24) });
  await page.reload();
  await expect(card.getByRole("switch", { name: "启用分机" })).not.toBeChecked();
  await expect(card.getByLabel("分机密码")).toHaveValue("");
});

test("switching devices clears unsaved credentials and loads the selected account", async ({ page }) => {
  const { card, saves } = await mockSIPSettings(page, multi, devices);
  await page.goto("/devices?device=usb-modem&tab=config");
  await expect(card.getByLabel("分机号")).toHaveValue("6001");
  await card.getByLabel("分机密码").fill("a".repeat(20));
  await page.locator(".device-list-item").getByRole("button", { name: /Modem B/ }).click();
  await expect(card.getByLabel("分机号")).toHaveValue("6002");
  await expect(card.getByLabel("分机密码")).toHaveValue("");
  await expect(card.getByText("分机已注册")).toBeVisible();
  await card.getByRole("button", { name: "保存分机设置" }).click();
  await expect(card.getByText("SIP 设置已应用。")).toBeVisible();
  expect(saves).toEqual([{ ...mobile, revision: "current", password: "" }]);
});

test("shares the enabled Yak extension between SMS and call tests, excluding lock-screen alerts", async ({ page }) => {
  const { card } = await mockSIPSettings(page, {
    ...multi, additional_extensions: [
      ...multi.additional_extensions, { ...mobile, device_id: "usb-3", extension: "6003", enabled: false },
    ],
  }, devices);
  const requests: unknown[] = [];
  await page.route("**/api/settings/yak-push", route => route.fulfill({ json: { data: {
    available: true, configured: true, calls_enabled: true, sms_enabled: true, state: "ready",
  } } }));
  await page.route("**/api/settings/yak-push/test", route => {
    const body = route.request().postDataJSON();
    requests.push(body);
    return route.fulfill({ json: { data: { kind: body.kind, success: true } } });
  });
  await page.goto("/settings");
  await expect(card.getByRole("link", { name: /Modem B/ })).toContainText("6002");
  const yak = page.getByRole("region", { name: /YakPhone 自建推送/ });
  const select = yak.getByLabel("测试分机");
  await expect(select.getByRole("option")).toHaveCount(2);
  await select.selectOption("6002");
  await yak.getByRole("button", { name: "发送测试消息" }).click();
  await expect(yak.getByText("分机 6002 已确认收到测试消息。")).toBeVisible();
  await yak.getByRole("button", { name: "拨打测试电话" }).click();
  await expect(yak.getByText("测试电话已接通。")).toBeVisible();
  await yak.getByRole("button", { name: "测试锁屏提醒" }).click();
  await expect(yak.getByText("锁屏提醒已提交给推送服务。")).toBeVisible();
  expect(requests).toEqual([
    { kind: "message", extension: "6002" }, { kind: "call", extension: "6002" }, { kind: "message" },
  ]);
});

test("allows a Yak message test without call wake-ups and explains how to register an offline extension", async ({ page }) => {
  await mockSIPSettings(page, multi, devices);
  await page.route("**/api/settings/yak-push", route => route.fulfill({ json: { data: {
    available: true, configured: true, calls_enabled: false, sms_enabled: true, state: "ready",
  } } }));
  await page.route("**/api/settings/yak-push/test", route => {
    expect(route.request().postDataJSON()).toEqual({ kind: "message", extension: "6002" });
    return route.fulfill({ status: 409, json: { error: { code: "yak_message_offline" } } });
  });
  await page.goto("/settings");
  const yak = page.getByRole("region", { name: /YakPhone 自建推送/ });
  await expect(yak.getByRole("button", { name: "拨打测试电话" })).toBeDisabled();
  await yak.getByLabel("测试分机").selectOption("6002");
  await yak.getByRole("button", { name: "发送测试消息" }).click();
  await expect(yak.getByRole("alert")).toHaveText("请打开 YakPhone，等待分机 6002 通过 TLS 注册后再试。");
});

test("updates the listener without transmitting any device credentials", async ({ page }) => {
  const { saves, card, save } = await mockSIPSettings(page);
  await page.goto("/settings");
  const password = card.getByLabel("分机密码", { exact: true });
  const port = card.getByLabel("监听端口");
  await expect(card.getByText("分机已注册")).toBeVisible();
  await expect(card.getByText("sip.example.net:5061 · TLS · SDES-SRTP")).toBeVisible();
  await expect(password).toHaveCount(0);
  const expected = { enabled: true, extension: "6001", transport: "tls", mtls: true, srtp: true };
  await port.fill("5555");
  await save.click();
  await expect(card.getByRole("alert")).toContainText("无法监听该端口");
  await expect(card.getByText("sip.example.net:5061 · TLS · SDES-SRTP")).toBeVisible();
  await port.fill("5071");
  await save.click();
  await expect(card.getByText("sip.example.net:5071 · TLS · SDES-SRTP")).toBeVisible();
  expect(saves.at(-1)).toEqual({ ...expected, revision: "current", port: 5071 });
  await page.reload();
  await expect(password).toHaveCount(0);
  await expect(port).toHaveValue("5071");
});

test("locks public mTLS security while allowing a shared port change", async ({ page }) => {
  const { saves, card, save } = await mockSIPSettings(page, { ...multi, public_mtls: true, port: 45201 }, devices);
  await page.setViewportSize({ width: 390, height: 844 });
  await page.goto("/settings");
  const notice = card.getByRole("note", { name: "允许公网 IPv4 接入" });
  await expect(notice).toContainText(/TLS 1\.3.*mTLS.*SDES-SRTP.*不可关闭/);
  await expect(notice).toContainText(/TCP.*UDP.*共用同一端口号/);
  const transport = card.getByLabel("传输协议");
  await expect(transport).toHaveValue("tls");
  await expect(transport).toBeDisabled();
  await expect(transport.locator('option[value="udp"]')).toBeDisabled();
  for (const name of [/mTLS/, /SDES-SRTP/]) {
    const control = card.getByRole("switch", { name });
    await expect(control).toBeChecked();
    await expect(control).toBeDisabled();
  }
  const port = card.getByLabel("监听端口");
  await expect(port).toHaveAccessibleDescription(/修改端口.*防火墙/);
  await port.fill("45202");
  await save.click();
  await expect(card.getByText("sip.example.net:45202 · TLS · SDES-SRTP")).toBeVisible();
  expect(saves).toEqual([{
    enabled: true, extension: "6001", port: 45202, transport: "tls", mtls: true, srtp: true, revision: "current",
  }]);
  await expect(notice).toBeVisible();
});

test("makes TLS, media encryption and client authentication explicit before applying changes", async ({ page }) => {
  const { saves, card, save } = await mockSIPSettings(page);
  await page.goto("/settings");
  const transport = card.getByLabel("传输协议");
  await expect(card.getByText("允许公网 IPv4 接入")).toHaveCount(0);
  const mtls = card.getByRole("switch", { name: /mTLS/ });
  const srtp = card.getByRole("switch", { name: /SDES-SRTP/ });
  await expect(mtls).toBeChecked();
  await expect(srtp).toBeChecked();
  await mtls.click();
  await save.click();
  const dialog = page.getByRole("alertdialog");
  await expect(dialog).toContainText("关闭 mTLS");
  await dialog.getByRole("button", { name: "取消" }).click();
  expect(saves).toHaveLength(0);
  await transport.selectOption("udp");
  await expect(srtp).not.toBeChecked();
  await expect(mtls).not.toBeChecked();
  await expect(srtp).toBeDisabled();
  await expect(mtls).toBeDisabled();
  await save.click();
  await expect(dialog).toContainText("UDP 会以明文传输");
  await dialog.getByRole("button", { name: "仍然保存" }).click();
  await expect(card.getByText("192.168.50.1:5061 · UDP · RTP")).toBeVisible();
  expect(saves[0]).toMatchObject({ transport: "udp", mtls: false, srtp: false });
  await transport.selectOption("tls");
  await expect(srtp).toBeChecked();
  await expect(mtls).toBeChecked();
});

test("does not offer SIP password entry over HTTP", async ({ page }) => {
  const { saves, card, save } = await mockSIPSettings(page, multi, devices);
  await page.goto("http://vocat.test:17477/settings");
  await expect(card.getByRole("alert")).toContainText("请通过 HTTPS");
  await expect(card.locator("input")).toHaveCount(0);
  await expect(save).toHaveCount(0);
  await page.goto("http://vocat.test:17477/devices?device=usb-modem&tab=config");
  await expect(card.getByRole("alert")).toContainText("请通过 HTTPS");
  await expect(card.locator("input")).toHaveCount(0);
  expect(saves).toHaveLength(0);
});

const cert = { subject: "CN=sip.example.net", issuer: "CN=Test CA", expires_at: "2031-06-12T12:00:00Z", sha256: "AB:01" };
const root = { ...cert, subject: "CN=Client CA", sha256: "AB:02" };
const publicPEM = ["-----BEGIN CERTIFICATE-----", "ZmFrZQ==", "-----END CERTIFICATE-----"].join("\n");
const certificates = { server: cert, client_roots: [root], client_ca_pem: publicPEM, can_issue: true };
const file = (content: string) => ({ name: "fixture.pem", mimeType: "application/x-pem-file", buffer: Buffer.from(content) });

test("shows trust and issues a one-time protected file for the saved extension", async ({ page }) => {
  const { card, saves } = await mockSIPSettings(page, { certificates });
  const requests: unknown[] = [];
  await page.route("**/api/settings/sip/client-certificate", async (route) => {
    expect(route.request().method()).toBe("POST");
    requests.push(route.request().postDataJSON());
    await route.fulfill({ json: { data: { filename: "YakPhone-6001-mTLS.p12", pkcs12: "AAH/" } } });
  });
  await page.goto("/settings");
  await expect(card.getByText(cert.subject)).toBeVisible();
  await expect(card.getByText(root.subject)).toBeVisible();
  await expect(card.locator("time").first()).toHaveAttribute("datetime", cert.expires_at);
  await expect(card.getByText(root.sha256)).toBeHidden();
  await card.getByText("SHA-256 指纹").last().click();
  await expect(card.getByText(root.sha256)).toBeVisible();
  const caFile = page.waitForEvent("download");
  await card.getByRole("button", { name: "下载 CA 公钥证书" }).click();
  expect(await readFile(await (await caFile).path(), "utf-8")).toEqual(publicPEM);
  await card.getByLabel("监听端口").fill("5062");
  await expect(card.getByText(/YakPhone 客户端证书 · 分机 6001/)).toBeVisible();
  await card.getByRole("button", { name: "签发客户端证书" }).click();
  const password = card.getByLabel("导出密码", { exact: true });
  const issue = card.getByRole("button", { name: "签发并下载 .p12" });
  await expect(password).toHaveAttribute("type", "password");
  for (const invalid of ["short", "密".repeat(43), "🦊".repeat(4)]) {
    await password.fill(invalid);
    await issue.click();
    await expect(password).toHaveValue("");
    await expect(card.getByRole("alert")).toContainText("12 至 128");
  }
  expect(requests).toHaveLength(0);
  const testPassword = "密".repeat(4);
  await password.fill(testPassword);
  const downloaded = page.waitForEvent("download");
  await issue.click();
  const p12 = await downloaded;
  expect(p12.suggestedFilename()).toBe("YakPhone-6001-mTLS.p12");
  expect(await readFile(await p12.path())).toEqual(Buffer.from([0, 1, 255]));
  expect(requests).toEqual([{ revision: "current", password: testPassword }]);
  await expect(password).toHaveCount(0);
  expect(await page.evaluate(() => JSON.stringify([sessionStorage, localStorage]))).not.toContain(testPassword);
  await expect(card.getByLabel("监听端口")).toHaveValue("5062");
  expect(saves).toHaveLength(0);
});

test("configures TLS and client trust from scratch, confirms replacement, preserves unsaved SIP edits", async ({ page }) => {
  const { card, saves, settings } = await mockSIPSettings(page, { enabled: false, tls_available: false, mtls_available: false });
  const requests: unknown[] = [];
  const key = ["-----BEGIN " + "PRIVATE KEY-----", "fixture", "-----END " + "PRIVATE KEY-----"].join("\n");
  await page.route("**/api/settings/sip/certificates", async (route) => {
    expect(route.request().method()).toBe("PUT");
    const body = route.request().postDataJSON();
    requests.push(body);
    const isServer = body.kind === "server";
    await route.fulfill({ json: { data: {
      ...settings, revision: String(requests.length), tls_available: true, mtls_available: !isServer,
      certificates: { ...certificates, custom_server: true, custom_client_ca: !isServer && !body.restore,
        client_roots: isServer ? [] : [root], can_issue: !isServer && !body.restore },
    } } });
  });
  await page.goto("/settings");
  await expect(card.getByRole("button", { name: "签发客户端证书" })).toHaveCount(0);
  const port = card.getByLabel("监听端口");
  await port.fill("5080");
  const dialog = page.getByRole("alertdialog");
  const confirm = dialog.getByRole("button", { name: "确认应用" });
  await card.getByRole("button", { name: "导入服务端证书" }).click();
  await card.getByLabel("服务端证书链").setInputFiles(file(publicPEM));
  await card.getByLabel("服务端私钥").setInputFiles(file(key));
  const apply = card.getByRole("button", { name: "应用证书配置" });
  await apply.click();
  await expect(dialog).toContainText("更换服务端证书");
  await confirm.click();
  await expect(card.getByText(cert.subject)).toBeVisible();
  expect(requests[0]).toEqual({ kind: "server", revision: "current", restore: false, certificate_pem: publicPEM, key_pem: key });
  await expect(port).toHaveValue("5080");
  await card.getByRole("button", { name: "生成本地 CA" }).click();
  await expect(dialog).toContainText("替换 SIP 信任");
  await dialog.getByRole("button", { name: "取消" }).click();
  expect(requests).toHaveLength(1);
  await card.getByRole("button", { name: "生成本地 CA" }).click();
  await confirm.click();
  await expect(card.getByRole("button", { name: "签发客户端证书" })).toBeVisible();
  expect(requests[1]).toEqual({ kind: "generate_ca", revision: "1", restore: false, certificate_pem: "", key_pem: "" });
  await card.getByRole("button", { name: "导入客户端 CA" }).click();
  await card.getByRole("button", { name: "粘贴证书" }).click();
  const ca = card.getByLabel("客户端 CA 证书 (PEM)");
  await ca.fill(key);
  await expect(ca).toHaveValue("");
  await ca.fill(publicPEM);
  await card.getByLabel("客户端 CA 私钥 (PEM，可选)").setInputFiles(file(key));
  await apply.click();
  await confirm.click();
  await expect(ca).toHaveCount(0);
  expect(requests[2]).toEqual({ kind: "client_ca", revision: "2", restore: false, certificate_pem: publicPEM, key_pem: key });
  await card.getByRole("button", { name: "恢复默认客户端 CA" }).click();
  await expect(dialog).toContainText("如无默认证书");
  await confirm.click();
  await expect(card.getByRole("button", { name: "签发客户端证书" })).toHaveCount(0);
  expect(requests[3]).toEqual({ kind: "client_ca", revision: "3", restore: true, certificate_pem: "", key_pem: "" });
  await expect(port).toHaveValue("5080");
  expect(saves).toHaveLength(0);
});

test("surfaces invalid material and revision conflicts without echoing responses or secrets", async ({ page }) => {
  const { card } = await mockSIPSettings(page, { certificates: { client_ca_invalid: true, server_invalid: true } });
  await page.route("**/api/settings/sip/certificates", (route) => route.fulfill({
    status: 409, json: { error: { code: "sip_revision_conflict", message: "private error" } },
  }));
  await page.goto("/settings");
  await expect(card.getByText(/服务端证书校验失败/)).toBeVisible();
  await expect(card.getByText(/客户端 CA 校验失败/)).toBeVisible();
  await card.getByRole("button", { name: "生成本地 CA" }).click();
  await page.getByRole("alertdialog").getByRole("button", { name: "确认应用" }).click();
  await expect(card.getByText(/SIP 设置已变更/)).toBeVisible();
  await expect(card).not.toContainText("private error");
});
