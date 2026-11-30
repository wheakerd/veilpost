import { authActivity } from './activity'
import { AuthApiError, isDate, isRecord, responseError } from './auth'

// Backups move up to 64 MiB and run scrypt on the server, so they get a
// longer timeout than the 10 s of other requests: longer than the server's
// 5-minute route deadline, so the browser sees the server's answer. Like
// every write, neither call is retried automatically.
const timeout = 330_000

/** The largest backup the console creates or restores (64 MiB). */
export const maxBackupSize = 64 * 1024 * 1024

export interface CreatedBackup {
    file: Blob
    filename: string
}

export interface RestoredBackup {
    createdAt: string
    schemaVersion: number
    applicationVersion: string
}

async function send(url: string, init: RequestInit) {
    authActivity.pending++
    try {
        let response: Response
        try {
            response = await fetch(url, {
                method: 'POST',
                credentials: 'same-origin',
                cache: 'no-store',
                redirect: 'error',
                signal: AbortSignal.timeout(timeout),
                ...init,
            })
        } catch {
            throw new AuthApiError('SERVICE_UNAVAILABLE')
        }
        if (!response.ok) {
            const data: unknown = response.headers
                .get('content-type')
                ?.includes('application/json')
                ? await response.json().catch(() => null)
                : null
            throw responseError(response.status, data)
        }
        return response
    } finally {
        authActivity.pending--
    }
}

const filenamePattern = /filename="(veilpost-backup-\d{8}T\d{6}Z\.age)"/

export const backupApi = {
    /**
     * Creates an encrypted backup and returns it as a file to save. The
     * password, code and passphrase travel only in the request body.
     */
    async create(
        password: string,
        code: string,
        passphrase: string,
    ): Promise<CreatedBackup> {
        const response = await send('/api/backups', {
            headers: {
                Accept: 'application/octet-stream, application/json',
                'Content-Type': 'application/json',
                'X-Requested-With': 'Veilpost',
            },
            body: JSON.stringify({ password, code, passphrase }),
        })
        const filename = filenamePattern.exec(
            response.headers.get('content-disposition') ?? '',
        )?.[1]
        if (
            !filename ||
            !response.headers
                .get('content-type')
                ?.startsWith('application/octet-stream')
        )
            throw new AuthApiError('SERVICE_UNAVAILABLE')
        let file: Blob
        try {
            file = await response.blob()
        } catch {
            throw new AuthApiError('SERVICE_UNAVAILABLE')
        }
        if (!file.size) throw new AuthApiError('SERVICE_UNAVAILABLE')
        return { file, filename }
    },
    /**
     * Restores a backup on a console without accounts, with a setup token.
     * The parts go in the order the server reads them: token, passphrase,
     * file.
     */
    async restore(
        token: string,
        passphrase: string,
        file: Blob,
    ): Promise<RestoredBackup> {
        if (file.size > maxBackupSize)
            throw new AuthApiError('BACKUP_TOO_LARGE')
        const form = new FormData()
        form.append('token', token)
        form.append('passphrase', passphrase)
        form.append('backup', file, 'backup.age')
        const response = await send('/api/auth/setup/restore', {
            headers: {
                Accept: 'application/json',
                'X-Requested-With': 'Veilpost',
            },
            body: form,
        })
        const data: unknown = await response.json().catch(() => null)
        if (
            !isRecord(data) ||
            !isDate(data.createdAt) ||
            typeof data.schemaVersion !== 'number' ||
            typeof data.applicationVersion !== 'string'
        )
            throw new AuthApiError('SERVICE_UNAVAILABLE')
        return {
            createdAt: data.createdAt,
            schemaVersion: data.schemaVersion,
            applicationVersion: data.applicationVersion,
        }
    },
}

/** Hands a created backup to the browser as a download. */
export function saveFile({ file, filename }: CreatedBackup) {
    const url = URL.createObjectURL(file)
    const link = document.createElement('a')
    link.href = url
    link.download = filename
    link.rel = 'noopener'
    link.style.display = 'none'
    document.body.append(link)
    link.click()
    link.remove()
    // The browser has taken the file once the click is handled.
    setTimeout(() => {
        URL.revokeObjectURL(url)
    }, 60_000)
}
