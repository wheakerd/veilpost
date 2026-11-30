import { readFile } from 'node:fs/promises'
import { expect } from '@playwright/test'
import { type Page } from '@playwright/test'
import {
    code,
    headers,
    noStoredSecrets,
    signIn,
    test,
    type Account,
} from './real-auth'

const passphrase = 'throwaway-browser-passphrase'

// Traces record typed values, requests, and responses: this file handles
// passwords, backup passphrases, or backup files, so it keeps none.
test.use({ trace: 'off' })

// Turns on two-step verification in the signed-in session with the previous
// time step, so the current step is still free for the backup.
async function signInWithTwoFactor(page: Page, account: Account) {
    await signIn(page, account)
    const setup = await (
        await page.request.post('/api/auth/two-factor/setup', {
            headers,
            data: { password: account.password },
        })
    ).json()
    const enabled = await page.request.post('/api/auth/two-factor/enable', {
        headers,
        data: { setupId: setup.setupId, code: code(setup.secret, -1) },
    })
    expect(enabled.status()).toBe(200)
    return setup.secret as string
}

test('a backup needs two-step verification and leads to turning it on', async ({
    page,
    account,
}) => {
    await signIn(page, account)
    await page.goto('/settings/security')
    const panel = page.getByRole('region', { name: '备份' })
    // Said plainly beside the disabled button, with the way to turn it on.
    await expect(panel.locator('p.backup-requirement')).toContainText(
        '创建备份需要先启用两步验证。',
    )
    await expect(
        panel.getByRole('button', { name: '创建备份', exact: true }),
    ).toBeDisabled()
    await panel.getByRole('button', { name: '前往设置两步验证' }).click()
    // The two-step section opens its first step with the password field.
    await expect(
        page.getByRole('heading', { name: '先确认是你本人' }),
    ).toBeVisible()
    await expect(page.getByLabel('当前密码')).toBeFocused()
})

test('a backup is created with the password and a code and downloaded', async ({
    page,
    account,
}, testInfo) => {
    const secret = await signInWithTwoFactor(page, account)
    // One code for the whole test: the replay at the end must reuse it even
    // when the time step changes meanwhile.
    const current = code(secret)
    await page.goto('/settings/security')
    const panel = page.getByRole('region', { name: '备份' })
    await panel.getByRole('button', { name: '创建备份', exact: true }).click()
    await expect(
        panel.getByText(/备份包含本控制台的所有账号和密钥/),
    ).toBeVisible()
    await expect(panel.getByLabel('当前密码')).toBeFocused()

    // Mismatched passphrases never reach the server.
    await panel.getByLabel('当前密码').fill(account.password)
    await panel.getByLabel('验证码', { exact: true }).fill(current)
    await panel.getByLabel('备份口令', { exact: true }).fill(passphrase)
    await panel.getByLabel('再次输入备份口令').fill(`${passphrase}-x`)
    await panel.getByRole('button', { name: '创建并下载' }).click()
    await expect(panel.getByRole('alert')).toContainText(
        '两次输入的备份口令不一致',
    )

    // A wrong password is refused and only the password is cleared.
    await panel.getByLabel('当前密码').fill('incorrect-password-here')
    await panel.getByLabel('再次输入备份口令').fill(passphrase)
    await panel.getByRole('button', { name: '创建并下载' }).click()
    await expect(panel.getByRole('alert')).toContainText('当前密码不正确')
    await expect(panel.getByLabel('当前密码')).toHaveValue('')
    await expect(panel.getByLabel('当前密码')).toBeFocused()

    await panel.getByLabel('当前密码').fill(account.password)
    const download = page.waitForEvent('download')
    await panel.getByRole('button', { name: '创建并下载' }).click()
    const file = await download
    expect(file.suggestedFilename()).toMatch(
        /^veilpost-backup-\d{8}T\d{6}Z\.age$/,
    )
    const path = await file.path()
    const content = await readFile(path)
    expect(content.subarray(0, 32).toString()).toBe(
        'age-encryption.org/v1\n-> scrypt ',
    )
    await file.delete()
    await expect(panel.getByRole('status')).toContainText(
        file.suggestedFilename(),
    )
    // The form closed and nothing secret stayed behind.
    await expect(panel.getByLabel('备份口令', { exact: true })).toHaveCount(0)
    await noStoredSecrets(page, account)
    const stored = await page.evaluate(() =>
        JSON.stringify({ ...localStorage, ...sessionStorage }),
    )
    expect(stored).not.toContain(passphrase)
    await page.screenshot({
        path: testInfo.outputPath('backup-created.png'),
        fullPage: true,
    })

    // The same code cannot create a second backup.
    await panel.getByRole('button', { name: '创建备份', exact: true }).click()
    await panel.getByLabel('当前密码').fill(account.password)
    await panel.getByLabel('验证码', { exact: true }).fill(current)
    await panel.getByLabel('备份口令', { exact: true }).fill(passphrase)
    await panel.getByLabel('再次输入备份口令').fill(passphrase)
    await panel.getByRole('button', { name: '创建并下载' }).click()
    await expect(panel.getByRole('alert')).toContainText('验证码不正确')
    await expect(panel.getByLabel('验证码', { exact: true })).toHaveValue('')
})
