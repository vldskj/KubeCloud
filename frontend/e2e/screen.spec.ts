import { expect, test } from "@playwright/test";
import type { APIRequestContext, Page } from "@playwright/test";

// The screen console: a running CirrOS VM's screen shows in the console tab, takes Ctrl+Alt+Del, fits the card,
// and a second page that opens it takes it over.
const project = "platform";
const suffix = String(Date.now() % 100000);
const name = `e2e-screen-${suffix}`;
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
  }
});

async function consoleStatus(request: APIRequestContext) {
  return (await (await request.get(`/api/v1/projects/${project}/vms/${vmId}/console`)).json()).data;
}

async function openScreen(page: Page) {
  await page.goto(`/projects/${project}/vms/${vmId}`);
  await page.getByRole("tab", { name: "콘솔" }).click();
  await page.getByRole("radiogroup", { name: "콘솔" }).getByText("화면", { exact: true }).click();
}

test("show a running VM's screen and send Ctrl+Alt+Del", async ({ page, browser, request }) => {
  test.setTimeout(15 * 60 * 1000);
  const created = await request.post(`/api/v1/projects/${project}/vms`, {
    data: { name, imageId: "platform-cirros", machineTypeId: "small", cloudInit: { username: "cirros", password: "gocubsgo" } },
  });
  expect(created.status()).toBe(201);
  vmId = (await created.json()).data.id;
  await expect
    .poll(async () => (await (await request.get(`/api/v1/projects/${project}/vms`)).json()).data.find((v: { id: string }) => v.id === vmId)?.status, {
      timeout: 8 * 60 * 1000,
    })
    .toBe("Running");

  await openScreen(page);
  const screen = page.getByTestId("screen");
  await expect(page.getByText("연결됨")).toBeVisible({ timeout: 60 * 1000 });
  const canvas = screen.locator("canvas");
  await expect(canvas).toBeVisible();
  const box = await canvas.boundingBox();
  expect(box && box.width > 0 && box.height > 0).toBe(true);
  // Scaled to fit: the page does not scroll sideways.
  expect(await page.evaluate(() => document.documentElement.scrollWidth <= document.documentElement.clientWidth)).toBe(true);
  expect((await consoleStatus(request)).screenInUse).toBe(true);
  expect((await consoleStatus(request)).inUse).toBe(false); // the serial console is a separate session

  const ctrlAltDel = page.getByRole("button", { name: "Ctrl+Alt+Del 보내기" });
  await expect(ctrlAltDel).toBeEnabled();
  await ctrlAltDel.click();
  await expect(page.getByText("연결됨")).toBeVisible();

  // A second page takes the screen over: it asks first, then the first page says so.
  const other = await browser.newPage({ storageState: await page.context().storageState() });
  await other.addInitScript(() => window.localStorage.setItem("fjord-language", "ko"));
  await openScreen(other);
  await other.getByRole("button", { name: "기존 세션 끊고 연결" }).click();
  await expect(other.getByText("연결됨")).toBeVisible({ timeout: 60 * 1000 });
  await expect(page.getByText("다른 세션이 화면을 가져갔습니다")).toBeVisible({ timeout: 30 * 1000 });

  // Leaving the screen closes it.
  await other.getByRole("radiogroup", { name: "콘솔" }).getByText("시리얼", { exact: true }).click();
  await expect.poll(async () => (await consoleStatus(request)).screenInUse, { timeout: 30 * 1000 }).toBe(false);
  await other.close();
});
