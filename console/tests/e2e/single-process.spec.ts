import { test, expect } from "@playwright/test";
import { registerMockRoutes } from "./fixtures/mock-routes";

test("single process overview and workers page agree", async ({ page }) => {
  await registerMockRoutes(page, { scenario: "single-process" });
  await page.goto("/");

  const summary = page.getByTestId("cluster-worker-summary");
  await expect(summary).toHaveText("单机，任务由本进程拉取");
  await expect(page.getByText("1 个 Worker")).toHaveCount(0);

  await page.getByTestId("view-nav-workers").click();
  await expect(page.getByTestId("workers-empty")).toContainText("单机，任务由本进程拉取");
  await expect(page.getByTestId("view-nav-badge-workers")).toHaveText("0");
});
