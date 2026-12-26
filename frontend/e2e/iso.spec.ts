import { expect, test } from "@playwright/test";

// An ISO install: a small public Linux ISO (Alpine virt) is registered, a VM is made from it on the create page's
// ISO tab, its console opens on the screen, and once stopped its CD-ROM is taken out. Commercial OS ISOs are
// never used here.
const project = "platform";
const suffix = String(Date.now() % 100000);
const isoName = `e2e-alpine-${suffix}`;
const vmName = `e2e-iso-${suffix}`;
const alpine = "https://dl-cdn.alpinelinux.org/alpine/v3.21/releases/x86_64/alpine-virt-3.21.3-x86_64.iso"; // 66,060,288 bytes
let isoId = "";
let vmId = "";

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    window.localStorage.setItem("fjord-language", "ko");
    window.localStorage.setItem("fjord-admin-mode", "false");
  });
});

test.afterAll(async ({ request }) => {
  if (vmId) {
    await request.delete(`/api/v1/projects/${project}/vms/${vmId}`);
    await expect
      .poll(async () => (await request.get(`/api/v1/projects/${project}/vms/${vmId}`)).status(), { timeout: 5 * 60 * 1000 })
      .toBe(404);
  }
  if (isoId) {
    await request.delete(`/api/v1/projects/${project}/images/${isoId}`);
  }
});

async function vm(request: import("@playwright/test").APIRequestContext) {
  return (await (await request.get(`/api/v1/projects/${project}/vms/${vmId}`)).json()).data;
}

test("install a VM from an ISO, see its screen, and eject the ISO", async ({ page, request }) => {
  test.setTimeout(25 * 60 * 1000);
  const registered = await request.post(`/api/v1/projects/${project}/images`, {
    data: { name: isoName, osType: "linux", sourceUrl: alpine, format: "iso" },
  });
  expect(registered.status()).toBe(201);
  isoId = (await registered.json()).data.id;
  await expect
    .poll(
      async () => {
        const images = (await (await request.get(`/api/v1/projects/${project}/images`)).json()).data;
        const image = images.find((i: { id: string }) => i.id === isoId);
        return `${image?.status}/${image?.cacheStatus}`;
      },
      { timeout: 10 * 60 * 1000 },
    )
    .toBe("Ready/Ready");

  // The create page: the ISO tab lists the ISO and hides the access account.
  await page.goto(`/projects/${project}/vms/new`);
  await page.getByLabel("가상 머신 이름").fill(vmName);
  await page.getByRole("tab", { name: "ISO에서 설치" }).click();
  await page.getByRole("radio", { name: new RegExp(isoName) }).check();
  await expect(page.getByText("접속 계정 (cloud-init)")).toHaveCount(0);
  await page.getByRole("radio", { name: "small" }).check();
  await page.getByRole("button", { name: "가상 머신 만들기" }).click();
  await page.waitForURL(/\/vms\/(?!new$)[^/]+$/);
  vmId = page.url().split("/").pop() ?? "";
  expect((await vm(request)).virtualMachine.installIsoAttached).toBe(true);
  await expect.poll(async () => (await vm(request)).runtimeStatus, { timeout: 8 * 60 * 1000 }).toBe("Running");
  await expect(page.getByText(`ISO 설치: ${isoName}`).first()).toBeVisible();

  // The console opens on the screen for an ISO install, and the installer's boot screen shows.
  await page.getByRole("tab", { name: "콘솔" }).click();
  await expect(page.getByText("연결됨")).toBeVisible({ timeout: 60 * 1000 });
  await expect(page.getByTestId("screen").locator("canvas")).toBeVisible();

  // While it runs, the CD-ROM stays in.
  await page.getByRole("tab", { name: "볼륨" }).click();
  const eject = page.getByRole("row", { name: new RegExp(isoName) }).getByRole("button", { name: "빼기" });
  await expect(eject).toBeDisabled();
  expect((await request.delete(`/api/v1/projects/${project}/vms/${vmId}/cdroms/0`)).status()).toBe(409);

  // Stopped, it comes out, and the install ISO cannot be deleted while the VM exists.
  expect((await request.post(`/api/v1/projects/${project}/vms/${vmId}/stop`)).status()).toBeLessThan(300);
  await expect.poll(async () => (await vm(request)).runtimeStatus, { timeout: 5 * 60 * 1000 }).toBe("Stopped");
  await expect(eject).toBeEnabled({ timeout: 30 * 1000 });
  await eject.click();
  await page.getByRole("dialog").getByRole("button", { name: "빼기" }).click();
  await expect(page.getByRole("row", { name: new RegExp(`${isoName}.*CD-ROM`) })).toHaveCount(0, { timeout: 30 * 1000 });
  expect((await vm(request)).virtualMachine.installIsoAttached).toBe(false);
  expect((await request.delete(`/api/v1/projects/${project}/images/${isoId}`)).status()).toBe(409);
});
