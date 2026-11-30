import { defineConfig, devices } from '@playwright/test'

export default defineConfig({
    testDir: './tests/e2e',
    fullyParallel: true,
    forbidOnly: Boolean(process.env.CI),
    retries: process.env.CI ? 1 : 0,
    reporter: 'list',
    use: {
        baseURL: 'http://127.0.0.1:4173',
        trace: 'retain-on-failure',
        // Optional installed Chrome; default is Playwright's bundled Chromium.
        channel: process.env.PLAYWRIGHT_CHANNEL || undefined,
    },
    projects: [
        {
            name: 'desktop',
            // First-run setup and restoring a backup need consoles without
            // accounts (projects setup and restore).
            testIgnore: ['setup.spec.ts', 'restore.spec.ts'],
            use: {
                ...devices['Desktop Chrome'],
                // The interface follows the browser language; tests that do not set
                // their own locale see Simplified Chinese.
                locale: 'zh-CN',
                viewport: { width: 1440, height: 1000 },
            },
        },
        {
            name: 'mobile',
            testIgnore: ['setup.spec.ts', 'restore.spec.ts'],
            use: {
                ...devices['Desktop Chrome'],
                locale: 'zh-CN',
                viewport: { width: 390, height: 844 },
                isMobile: true,
                hasTouch: true,
            },
        },
        {
            // A separate console whose database has no account yet; setup
            // succeeds there once, so its tests run in order.
            name: 'setup',
            testMatch: 'setup.spec.ts',
            use: {
                ...devices['Desktop Chrome'],
                baseURL: 'http://127.0.0.1:4174',
                locale: 'zh-CN',
                viewport: { width: 1440, height: 1000 },
            },
        },
        {
            // Another console without accounts, restored from a backup of the
            // main console once, so its tests run in order too.
            name: 'restore',
            testMatch: 'restore.spec.ts',
            use: {
                ...devices['Desktop Chrome'],
                baseURL: 'http://127.0.0.1:4175',
                locale: 'zh-CN',
                viewport: { width: 1440, height: 1000 },
            },
        },
    ],
    webServer: [
        {
            command: 'python3 ../../scripts/e2e-server.py',
            url: 'http://127.0.0.1:4173',
            env: { OPEN_BROWSER: 'false' },
            timeout: 180_000,
            reuseExistingServer: false,
            // SIGTERM lets e2e-server.py drop its test database and remove a
            // database container it started; the default is SIGKILL.
            gracefulShutdown: { signal: 'SIGTERM', timeout: 30_000 },
        },
        {
            command:
                'python3 ../../scripts/e2e-server.py --instance setup --port 4174',
            url: 'http://127.0.0.1:4174',
            env: { OPEN_BROWSER: 'false' },
            timeout: 180_000,
            reuseExistingServer: false,
            // SIGTERM lets e2e-server.py drop its test database and remove a
            // database container it started; the default is SIGKILL.
            gracefulShutdown: { signal: 'SIGTERM', timeout: 30_000 },
        },
        {
            command:
                'python3 ../../scripts/e2e-server.py --instance restore --port 4175',
            url: 'http://127.0.0.1:4175',
            env: { OPEN_BROWSER: 'false' },
            timeout: 180_000,
            reuseExistingServer: false,
            gracefulShutdown: { signal: 'SIGTERM', timeout: 30_000 },
        },
    ],
})
