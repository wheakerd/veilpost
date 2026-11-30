import { randomUUID } from 'node:crypto'
import { expect, test, type Page } from '@playwright/test'
import { issueSetupToken } from './real-auth'

// These tests run against the setup console (port 4174), whose database has
// no account until the third test creates one, so they run in order.
test.describe.configure({ mode: 'serial' })

// Traces record typed values, requests, and responses: this file handles
// passwords, backup passphrases, or backup files, so it keeps none.
test.use({ trace: 'off' })

const password = `Setup-${randomUUID()}`
const invalidToken =
    '初始化令牌无效、已使用或已过期，请使用终端中最新打印的链接或令牌。'

async function fillAccount(page: Page, first: string, second = first) {
    await page.getByLabel('账号', { exact: true }).fill('admin')
    await page.getByLabel('密码', { exact: true }).fill(first)
    await page.getByLabel('再次输入密码', { exact: true }).fill(second)
    await page.getByRole('button', { name: '创建并登录' }).click()
}

test('the sign-in page points to setup while no administrator exists', async ({
    page,
}) => {
    await page.goto('/nodes')
    await expect(page).toHaveURL(/\/login\?redirect=/)
    await expect(page.getByText('make setup-token')).toBeVisible()
    await expect(page.getByRole('button', { name: '登录' })).toBeDisabled()
    await page.getByRole('button', { name: '输入初始化令牌' }).click()
    await expect(page).toHaveURL(/\/setup$/)
    await expect(page.getByLabel('初始化令牌', { exact: true })).toBeVisible()
})

test('a rejected link leaves no token in the address bar', async ({ page }) => {
    await page.goto(`/setup#token=${'A'.repeat(43)}`)
    await expect(page.getByText(invalidToken)).toBeVisible()
    expect(await page.evaluate(() => location.href)).toBe(
        'http://127.0.0.1:4174/setup',
    )
    await expect(page.getByLabel('初始化令牌', { exact: true })).toHaveValue('')
    // A pasted token is checked by the server when the form is sent.
    await page.getByLabel('初始化令牌', { exact: true }).fill('B'.repeat(43))
    await fillAccount(page, password)
    await expect(page.getByText(invalidToken)).toBeVisible()
})

test('the setup link creates the administrator and signs it in', async ({
    page,
}) => {
    const issued = issueSetupToken()
    expect(issued.event).toBe('token')
    expect(issued.url).toBe(
        `http://127.0.0.1:4174/setup#token=${issued.token!}`,
    )
    await page.goto(issued.url!)
    await expect(page.getByText(/初始化链接剩余/)).toBeVisible()
    expect(await page.evaluate(() => location.href)).toBe(
        'http://127.0.0.1:4174/setup',
    )
    await expect(page.getByLabel('初始化令牌', { exact: true })).toHaveCount(0)

    // The form fits a phone screen without scrolling sideways.
    await page.setViewportSize({ width: 390, height: 844 })
    expect(
        await page.evaluate(
            () => document.documentElement.scrollWidth <= window.innerWidth,
        ),
    ).toBe(true)
    await page.setViewportSize({ width: 1440, height: 1000 })

    await fillAccount(page, password, `${password}x`)
    await expect(page.getByText('两次输入的密码不一致。')).toBeVisible()
    // The server rejects a short password without using up the token.
    await fillAccount(page, 'short-pass')
    await expect(page.getByText(/至少需要 12 个字符/)).toBeVisible()
    await fillAccount(page, password)
    await expect(page).toHaveURL(/\/settings\/security$/)

    const session = await page.request.get('/api/auth/session')
    expect(await session.json()).toMatchObject({
        status: 'authenticated',
        user: { username: 'admin', twoFactorEnabled: false },
    })
    const stored = await page.evaluate(() =>
        JSON.stringify([localStorage, sessionStorage]),
    )
    expect(stored).not.toContain(issued.token!)
    expect(stored).not.toContain(password)

    // Setup is over: the page closes and no new token is issued.
    await page.goto('/setup')
    await expect(page).toHaveURL('http://127.0.0.1:4174/')
    expect(issueSetupToken().event).toBe('complete')
})

test('after setup, signed-out visitors are sent to sign-in', async ({
    page,
}) => {
    await page.goto(`/setup#token=${'C'.repeat(43)}`)
    await expect(page).toHaveURL(/\/login$/)
    await expect(page.getByText('make setup-token')).toHaveCount(0)
    await expect(
        page.getByRole('button', { name: '输入初始化令牌' }),
    ).toHaveCount(0)
})
