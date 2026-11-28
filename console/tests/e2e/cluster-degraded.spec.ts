import { test, expect } from "@playwright/test";
import { registerMockRoutes } from "./fixtures/mock-routes";

test("cluster degraded scenario shows offline worker and mixed-risk tasks", async ({
  page,
}) => {
  await registerMockRoutes(page, { scenario: "cluster-degraded" });
  await page.goto("/");

  await expect(page.getByText("2 个 Worker")).toBeVisible();
  await page.getByTestId("view-nav-workers").click();
  await expect(
    page.getByTestId('worker-row-worker-b'),
  ).toBeVisible();
  await expect(
    page.getByTestId("worker-row-worker-b").getByText("离线"),
  ).toBeVisible();
  await expect(page.getByTestId("kpi-abnormal-value")).toHaveText("1");
  await expect(page.getByTestId("kpi-delayed-value")).toHaveText("1");

  await page.goto("/#/tasks");
  await expect(page.getByTestId("task-row-401")).toBeVisible();
  await expect(page.getByTestId("task-row-402")).toBeVisible();
  await expect(page.getByTestId("task-row-403")).toBeVisible();
});
