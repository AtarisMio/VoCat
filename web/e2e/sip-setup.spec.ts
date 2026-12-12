import { expect, test, type Page } from "@playwright/test";

type Device = { id: string; name: string };

async function mockSetup(page: Page, available = true) {
  await page.addInitScript(() => localStorage.setItem("vocat_disclaimer_agreed_at", String(Date.now())));
  const devices: Device[] = [{ id: "modem-A", name: "EC20 A" }, { id: "modem-B", name: "EC20 B" }];
  const requests: unknown[] = [];
  const failures: string[] = [];
  const responses: Record<string, unknown> = {
    "/api/auth/session": { authenticated: true, username: "admin", role: "Administrator", csrf_token: "mock-csrf" },
    "/api/settings/preferences": { language: "zh" },
    "/api/settings/security": { mode: "internal", allowed_cidrs: [], trust_proxy_headers: false },
    "/api/settings/tokens": { tokens: [] },
    "/api/devices": { devices },
    "/api/extensions": [],
    "/api/settings/sip": { configured: false, setup_available: available },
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
      responses[`/api/devices/${device.id}/overview`] = { devices: [{ ...config, healthy: false, physical_present: false }] };
    }
    if (path !== "/api/settings/sip/setup") {
      await route.fulfill({ json: { data: responses[path] ?? {} } });
      return;
    }
    expect(request.method()).toBe("POST");
    const body = request.postDataJSON();
    requests.push(body);
    const error = failures.shift();
    if (error) {
      await route.fulfill({ status: error === "sip_revision_conflict" ? 409 : 400, json: { error: { code: error } } });
      return;
    }
    const { password: _password, ...binding } = body;
    const saved = {
      ...binding, configured: true, setup_available: true, enabled: false, running: false, registered: false,
      server_name: body.server_name || body.listen_ip, revision: String(requests.length), password_set: true,
      transport: "tls", srtp: true, mtls: true, tls_available: false, mtls_available: false,
      certificates: { client_roots: [], client_ca_pem: "", custom_server: false, custom_client_ca: false, can_issue: false },
    };
    responses["/api/settings/sip"] = saved;
    await route.fulfill({ json: { data: saved } });
  });
  const card = page.getByRole("region", { name: /SIP 分机/ });
  const create = card.getByRole("button", { name: "创建 SIP 分机" });
  return { card, create, requests, devices, failures };
}

test("creates a disabled secure SIP extension and allows correcting its binding without resending secrets", async ({ page }) => {
  const { card, create, requests } = await mockSetup(page);
  await page.goto("/settings");
  await card.getByRole("link", { name: /EC20 B/ }).click();
  const password = "x".repeat(20);
  await expect(card.getByLabel("监听端口")).toHaveValue("5061");
  await expect(card.getByLabel("分机号")).toHaveValue("6001");
  await expect(card.getByLabel("分机密码")).toHaveAttribute("type", "password");
  await card.getByLabel("监听地址").fill("192.168.50.1");
  await card.getByLabel("允许的网段").fill("192.168.50.0/24");
  await card.getByLabel("分机密码").fill(password);
  await create.click();
  await expect(card.getByLabel("分机密码", { exact: true })).toHaveValue("");
  await card.getByRole("link", { name: "SIP 全局设置" }).click();
  await expect(card.getByRole("switch", { name: "启用 SIP 服务" })).not.toBeChecked();
  await expect(card.getByRole("switch", { name: /mTLS/ })).toBeChecked();
  await expect(card.getByRole("switch", { name: /SRTP/ })).toBeChecked();
  await expect(card.getByLabel("分机密码", { exact: true })).toHaveCount(0);
  const binding = {
    device_id: "modem-B", listen_ip: "192.168.50.1", lan: "192.168.50.0/24",
    server_name: "", port: 5061, extension: "6001",
  };
  expect(requests).toEqual([{ ...binding, password }]);
  await card.getByRole("button", { name: "修改监听设置" }).click();
  await expect(card.getByLabel(/分机密码|分机号|通话设备/)).toHaveCount(0);
  const save = card.getByRole("button", { name: "保存监听设置" });
  await card.getByLabel("SIP 服务器域名").fill("sip.example.net");
  await card.getByLabel("允许的网段").fill("192.168.50.0/25");
  await save.click();
  await expect(card.getByText("192.168.50.0/25", { exact: true })).toBeVisible();
  expect(requests[1]).toEqual({ ...binding, revision: "1", server_name: "sip.example.net", lan: "192.168.50.0/25" });
});

test("validates a private address and CIDR, credentials and ports before sending setup", async ({ page }) => {
  const { card, create, devices, requests, failures } = await mockSetup(page);
  devices.pop();
  await page.goto("/devices?device=modem-A&tab=config");
  const check = async (field: string, value: string, error: string) => {
    await card.getByLabel(field).fill(value);
    await create.click();
    await expect(card.getByRole("alert")).toContainText(error);
  };
  await check("监听地址", "0.0.0.0", "私有或回环 IPv4");
  await check("监听地址", "172.32.0.1", "私有或回环 IPv4");
  await card.getByLabel("监听地址").fill("172.16.1.1");
  await check("允许的网段", "172.16.0.0/11", "CIDR");
  await check("允许的网段", "172.16.2.0/24", "CIDR");
  await card.getByLabel("允许的网段").fill("172.16.1.0/24");
  await check("SIP 服务器域名", "https://sip.example.net:5061", "不含协议或端口");
  await card.getByLabel("SIP 服务器域名").fill("sip.example.net");
  await check("分机号", "600A", "1 至 16 位数字");
  await card.getByLabel("分机号").fill("6001");
  await check("监听端口", "65536", "1 至 65535");
  await card.getByLabel("监听端口").fill("5061");
  await check("分机密码", "短密码", "16 至 256 字节");
  expect(requests).toHaveLength(0);
  await card.getByLabel("分机密码").fill("x".repeat(16));
  failures.push("sip_invalid", "sip_revision_conflict", "sip_save_failed");
  for (const error of ["请检查通话设备", "请重新加载", "保存 SIP 设置失败"]) {
    await create.click();
    await expect(card.getByRole("alert")).toContainText(error);
  }
  expect(requests).toHaveLength(3);
});

test("offers setup only for eligible servers with a device", async ({ page }) => {
  const { card, create, devices } = await mockSetup(page);
  devices.length = 0;
  await page.goto("/settings");
  await expect(card.getByText("请先在设备管理中添加设备。")).toBeVisible();
  await expect(create).toHaveCount(0);
  devices.push({ id: "modem-A", name: "EC20 A" });
  await page.reload();
  await card.getByRole("link", { name: /EC20 A/ }).click();
  await expect(create).toBeVisible();
  await page.route("**/api/settings/sip", (route) => route.fulfill({ json: { data: { configured: false, setup_available: false } } }));
  await page.reload();
  await expect(card.getByText("当前部署未配置 SIP 分机。")).toBeVisible();
  await expect(create).toHaveCount(0);
});
