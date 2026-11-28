import { test, expect } from "@playwright/test";
import { registerMockRoutes } from "./fixtures/mock-routes";

test("lease risk scenario surfaces stale lease labels in list and detail views", async ({
  page,
}) => {
  const leaseRequests: string[] = [];
  page.on("request", (request) => {
    if (/\/api\/tasks\/[^/]+\/lease$/.test(new URL(request.url()).pathname)) {
      leaseRequests.push(request.url());
    }
  });

  await registerMockRoutes(page, { scenario: "lease-risk" });
  await page.goto("/#/tasks");

  await expect(
    page
      .locator("tr", { hasText: "task-stale-lease" })
      .getByText("风险", { exact: true }),
  ).toBeVisible();
  expect(leaseRequests).toEqual([]);
  await page.getByTestId("task-detail-trigger-501").click();
  await expect(page.getByTestId("task-drawer")).toBeVisible();
  await expect.poll(() => leaseRequests.map((url) => new URL(url).pathname)).toEqual([
    "/api/tasks/501/lease",
  ]);
  await expect(
    page.getByTestId("task-drawer").getByText("Lease 状态").first(),
  ).toBeVisible();
  await expect(
    page.getByTestId("task-drawer-worker").getByText("worker-stale"),
  ).toBeVisible();
});
