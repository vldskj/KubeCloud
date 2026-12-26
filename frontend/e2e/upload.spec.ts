import { expect, test } from "@playwright/test";
import type { APIRequestContext } from "@playwright/test";
import { request as httpRequest } from "node:http";
import { mkdir, readFile, writeFile } from "node:fs/promises";
import { existsSync } from "node:fs";
import path from "node:path";

// Image uploads: a CirrOS file uploaded from the register dialog becomes an image a VM boots from; an upload
// that breaks off, and one whose file never comes, end Failed and their volume goes.
const project = "platform";
const suffix = String(Date.now() % 100000);
const uploadName = `e2e-upload-${suffix}`;
const brokenName = `e2e-upload-broken-${suffix}`;
const idleName = `e2e-upload-idle-${suffix}`;
const vmName = `e2e-upload-vm-${suffix}`;
const cirrosUrl = "https://download.cirros-cloud.net/0.6.2/cirros-0.6.2-x86_64-disk.img";
const cirrosFile = path.join(import.meta.dirname, "..", "test-results", "cirros-0.6.2-x86_64-disk.img");
const vmIds: string[] = [];

type Image = {
  id: string;
  name: string;
  status: string;
  cacheStatus?: string;
  statusMessage?: string;
  progress?: number;
};

test.beforeEach(async ({ page }) => {
  await page.addInitScript(() => {
    window.localStorage.setItem("fjord-language", "ko");
    window.localStorage.setItem("fjord-admin-mode", "false");
  });
});

test.afterAll(async ({ request }) => {
  for (const id of vmIds) {
    await request.delete(`/api/v1/projects/${project}/vms/${id}`);
  }
  await expect
    .poll(
      async () => {
        const vms = (await (await request.get(`/api/v1/projects/${project}/vms`)).json()).data ?? [];
        return vms.filter((v: { id: string }) => vmIds.includes(v.id)).length;
      },
      { timeout: 3 * 60 * 1000 },
    )
    .toBe(0);
  for (const image of await images(request)) {
    if ([uploadName, brokenName, idleName].includes(image.name)) {
      await request.delete(`/api/v1/projects/${project}/images/${image.id}`);
    }
  }
});

async function images(request: APIRequestContext): Promise<Image[]> {
  return (await (await request.get(`/api/v1/projects/${project}/images`)).json()).data ?? [];
}

async function image(request: APIRequestContext, name: string): Promise<Image | undefined> {
  return (await images(request)).find((i) => i.name === name);
}

async function cirros(): Promise<Buffer> {
  if (!existsSync(cirrosFile)) {
    const response = await fetch(cirrosUrl);
    expect(response.ok).toBe(true);
    await mkdir(path.dirname(cirrosFile), { recursive: true });
    await writeFile(cirrosFile, Buffer.from(await response.arrayBuffer()));
  }
  return readFile(cirrosFile);
}

async function register(request: APIRequestContext, name: string, file: Buffer) {
  const response = await request.post(`/api/v1/projects/${project}/images`, {
    data: {
      name,
      source: "upload",
      osType: "linux",
      format: "disk",
      fileName: `${name}.img`,
      fileBytes: file.length,
      header: file.subarray(0, 512).toString("base64"),
    },
  });
  expect(response.status()).toBe(201);
  return (await response.json()).data as Image;
}

test("upload a CirrOS file from the register dialog and boot a VM from it", async ({ page, request }) => {
  test.setTimeout(30 * 60 * 1000);
  await cirros();

  await page.goto(`/projects/${project}/images`);
  await page.getByRole("button", { name: "이미지 등록" }).click();
  const dialog = page.getByRole("dialog", { name: "프로젝트 이미지 등록" });
  await dialog.getByText("파일 업로드").click();
  await dialog.getByLabel("이미지 파일").setInputFiles(cirrosFile);
  await dialog.getByLabel("이미지 이름").fill(uploadName);
  await expect(dialog.getByLabel("형식")).toHaveValue("disk");
  await dialog.getByRole("button", { name: "이미지 등록" }).click();
  await expect(dialog).toBeHidden();

  // The file keeps going while the user moves to another screen.
  await expect(page.getByText("업로드가 끝날 때까지 이 탭을 닫지 마세요")).toBeVisible();
  // Through the menu: loading the page again would cut the upload off.
  await page.getByRole("link", { name: "가상 머신", exact: true }).click();
  await expect(page.getByText("업로드가 끝날 때까지 이 탭을 닫지 마세요")).toBeHidden(); // shown on image lists only
  await page.getByRole("link", { name: "이미지", exact: true }).click();
  await expect(page.getByText(/업로드 중|가져오는 중|사용 가능/).first()).toBeVisible();
  await expect
    .poll(async () => (await image(request, uploadName))?.status, {
      timeout: 10 * 60 * 1000,
    })
    .toBe("Ready");
  const uploaded = (await image(request, uploadName))!;
  expect(uploaded.cacheStatus).toBe("Ready");

  const created = await request.post(`/api/v1/projects/${project}/vms`, {
    data: {
      name: vmName,
      imageId: uploaded.id,
      machineTypeId: "small",
      cloudInit: { username: "cirros", password: "gocubsgo" },
    },
  });
  expect(created.status()).toBe(201);
  const vmId = (await created.json()).data.id;
  vmIds.push(vmId);
  await expect
    .poll(
      async () =>
        (await (await request.get(`/api/v1/projects/${project}/vms`)).json()).data.find(
          (v: { id: string }) => v.id === vmId,
        )?.status,
      {
        timeout: 8 * 60 * 1000,
      },
    )
    .toBe("Running");
  await expect
    .poll(
      async () =>
        (await (await request.get(`/api/v1/projects/${project}/vms/${vmId}/console/log`)).json()).data?.log ?? "",
      {
        timeout: 5 * 60 * 1000,
      },
    )
    .toContain("login as 'cirros'");
});

test("an upload that breaks off ends Failed", async ({ request, baseURL }) => {
  test.setTimeout(10 * 60 * 1000);
  const file = await cirros();
  const registered = await register(request, brokenName, file);
  expect(registered.status).toBe("Uploading");

  // Half the file, then the connection goes.
  const url = new URL(`/api/v1/projects/${project}/images/${registered.id}/upload`, baseURL);
  // The login session, when the console has logins.
  const cookie = (await request.storageState()).cookies.map((c) => `${c.name}=${c.value}`).join("; ");
  await new Promise<void>((resolve) => {
    const put = httpRequest(url, {
      method: "PUT",
      headers: {
        "Content-Type": "application/octet-stream",
        "Content-Length": file.length,
        ...(cookie ? { Cookie: cookie } : {}),
      },
    });
    put.on("error", () => resolve());
    put.on("response", () => resolve());
    put.write(file.subarray(0, file.length / 2), () =>
      setTimeout(() => {
        put.destroy();
        resolve();
      }, 5000),
    );
  });

  await expect
    .poll(async () => (await image(request, brokenName))?.status, {
      timeout: 3 * 60 * 1000,
    })
    .toBe("Failed");
  expect((await image(request, brokenName))?.statusMessage).toBe("업로드가 끊겼습니다");
  // A second try on the same image is refused: it is registered again instead.
  const again = await request.put(`/api/v1/projects/${project}/images/${registered.id}/upload`, {
    headers: { "Content-Type": "application/octet-stream" },
    data: file,
  });
  expect(again.status()).toBe(409);
  expect((await again.json()).error.code).toBe("IMAGE_NOT_UPLOADING");
});

test("an upload whose file never comes ends Failed after ten minutes", async ({ request }) => {
  test.setTimeout(20 * 60 * 1000);
  const file = await cirros();
  const registered = await register(request, idleName, file);
  const started = Date.now();
  await expect
    .poll(async () => (await image(request, idleName))?.status, {
      timeout: 15 * 60 * 1000,
      intervals: [15000],
    })
    .toBe("Failed");
  const minutes = (Date.now() - started) / 60000;
  console.log(`idle upload failed after ${minutes.toFixed(1)} minutes`);
  expect(minutes).toBeGreaterThanOrEqual(9.5);
  expect((await image(request, idleName))?.statusMessage).toBe("업로드가 끊겼습니다");
  expect(registered.status).toBe("Uploading");
});
