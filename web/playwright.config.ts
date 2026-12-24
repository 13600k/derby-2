import { defineConfig } from '@playwright/test';

export default defineConfig({
  testDir: 'e2e',
  outputDir: '../test-results',
  timeout: 45_000,
  workers: 4,
  fullyParallel: true,
  reporter: [['list']],
  use: { actionTimeout: 10_000, channel: 'chrome', viewport: { width: 1440, height: 900 }, permissions: ['clipboard-read', 'clipboard-write'] },
});
