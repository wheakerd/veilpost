import { randomUUID } from 'node:crypto'
import { execFileSync } from 'node:child_process'
import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import { expect, test, type Page } from '@playwright/test'
import { code, headers, issueSetupToken, login } from './real-auth'

// These tests run against the restore console (port 4175), whose database
// has no account until the last test restores a backup of the main console
// (port 4173) into it, so they run in order.
test.describe.configure({ mode: 'serial' })

// Traces record typed values, requests, and responses: this file handles
// passwords, backup passphrases, or backup files, so it keeps none.
test.use({ trace: 'off' })

const main = 'http://127.0.0.1:4173'
const passphrase = `Restore-${randomUUID()}`
const root = resolve(import.meta.dirname, '../../../..')
const account = {
    username: `e2e_${randomUUID().replaceAll('-', '').slice(0, 20)}`,
    password: `E2e-${randomUUID()}`,
}
let secret = ''
let backup: Buffer | undefined

// An administrator with two-step verification on the main console, and a
// backup of that console made through the real API.
async function makeBackup(page: Page) {
    const info = JSON.parse(
        readFileSync(resolve(root, '.runtime/e2e/session.json'), 'utf8'),
    )
    execFileSync(
        resolve(root, 'app/backend/bin/veilpost-api'),
        ['admin-create', '--username', account.username, '--password-stdin'],
        {
            env: {
                ...process.env,
                ...info.database,
                VPN_ENV: 'development',
                VPN_DATA_DIR: info.dataDir,
            },
            input: `${account.password}\n`,
            stdio: ['pipe', 'pipe', 'pipe'],
        },
    )
    const request = page.context().request
    await request.post(`${main}/api/auth/login`, { headers, data: account })
    const setup = await (
        await request.post(`${main}/api/auth/two-factor/setup`, {
            headers,
            data: { password: account.password },
        })
    ).json()
    secret = setup.secret
    // Each operation uses a later time step than the one before.
    const enabled = await request.post(`${main}/api/auth/two-factor/enable`, {
        headers,
        data: { setupId: setup.setupId, code: code(secret, -1) },
    })
    expect(enabled.status()).toBe(200)
    const created = await request.post(`${main}/api/backups`, {
        headers,
        data: { password: account.password, code: code(secret), passphrase },
    })
    expect(created.status()).toBe(200)
    await request.post(`${main}/api/auth/logout`, { headers, data: {} })
    await page.context().clearCookies()
    return created.body()
}

async function openRestore(page: Page) {
    const issued = issueSetupToken('restore')
    await page.goto(issued.url!)
    await expect(page.getByText(/初始化链接剩余/)).toBeVisible()
    await page.getByRole('button', { name: '改为从备份恢复' }).click()
    await expect(
        page.getByRole('heading', { name: '从备份恢复控制台' }),
    ).toBeVisible()
}

async function restore(page: Page, file: Buffer, value: string) {
    await page.locator('input[type=file]').setInputFiles({
        name: 'veilpost-backup.age',
        mimeType: 'application/octet-stream',
        buffer: file,
    })
    await expect(page.getByTestId('backup-file')).toContainText(
        'veilpost-backup.age',
    )
    await page.getByLabel('备份口令', { exact: true }).fill(value)
    await page.getByRole('button', { name: '恢复备份' }).click()
}

test('a wrong passphrase or a damaged file changes nothing', async ({
    page,
}) => {
    backup = await makeBackup(page)
    await openRestore(page)
    // Nothing is sent without a file.
    await page.getByLabel('备份口令', { exact: true }).fill(passphrase)
    await page.getByRole('button', { name: '恢复备份' }).click()
    await expect(page.getByRole('alert')).toContainText('请选择备份文件。')

    await restore(page, backup, 'not-the-right-passphrase')
    await expect(page.getByRole('alert')).toContainText(
        '备份口令不正确，无法打开这个备份。',
    )
    await expect(page.getByLabel('备份口令', { exact: true })).toHaveValue('')
    await expect(page.getByLabel('备份口令', { exact: true })).toBeFocused()

    const damaged = Buffer.from(backup)
    damaged[damaged.length - 40]! ^= 1
    await restore(page, damaged, passphrase)
    await expect(page.getByRole('alert')).toContainText(
        '这个文件不是 Veilpost 备份，或已损坏、被修改。',
    )
    // The console still has no account and keeps offering setup.
    const session = await page.request.get('/api/auth/session')
    expect(await session.json()).toEqual({
        status: 'anonymous',
        setupRequired: true,
    })
    // The restore form fits a phone screen without scrolling sideways.
    await page.setViewportSize({ width: 390, height: 844 })
    expect(
        await page.evaluate(
            () => document.documentElement.scrollWidth <= window.innerWidth,
        ),
    ).toBe(true)
})

test('a backup restores the console and its accounts sign in again', async ({
    page,
}, testInfo) => {
    await openRestore(page)
    await restore(page, backup!, passphrase)
    await expect(
        page.getByRole('heading', { name: '备份已恢复' }),
    ).toBeVisible()
    await expect(page.getByText('veilpost bind-domain')).toBeVisible()
    await page.screenshot({
        path: testInfo.outputPath('restore-done.png'),
        fullPage: true,
    })
    const stored = await page.evaluate(() =>
        JSON.stringify({ ...localStorage, ...sessionStorage }),
    )
    expect(stored).not.toContain(passphrase)
    await page.getByRole('button', { name: '前往登录' }).click()
    await expect(page).toHaveURL(/\/login$/)
    // The administrator signs in with the old password and authenticator.
    await login(page, account)
    await expect(page).toHaveURL(/\/login\/verify/)
    await page.getByLabel('验证码', { exact: true }).fill(code(secret, 1))
    await page.getByRole('button', { name: '验证并登录' }).click()
    await expect(page).toHaveURL('http://127.0.0.1:4175/')
    // Setup is over: the setup page sends visitors to sign-in.
    await page.goto('/setup')
    await expect(page).not.toHaveURL(/\/setup/)
})
