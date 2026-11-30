<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, ref } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { I18nT, useI18n } from 'vue-i18n'
import PasswordField from '@/components/PasswordField.vue'
import AuthFeedback from '@/components/AuthFeedback.vue'
import {
    authApi,
    AuthApiError,
    authErrorMessage,
    setupCommand,
} from '@/api/auth'
import { backupApi, maxBackupSize, type RestoredBackup } from '@/api/backups'
import { formatDateTime, formatNumber } from '@/i18n/format'
import type { UploadFile } from 'element-plus'
import { useAuthStore } from '@/stores/auth'
import { useInterfaceMotion } from '@/composables/useInterfaceMotion'
import { enterConsole, shake } from '@/composables/useSignInExit'

const { t } = useI18n()
const auth = useAuthStore()
const route = useRoute()
const router = useRouter()
const { reduceMotion } = useInterfaceMotion()

// The setup link carries the token in the fragment, which browsers never
// send to the server. Take it, then drop it from the address bar at once so
// it stays only in this component's memory.
const linked = /^#token=([A-Za-z0-9_-]{43})$/.exec(route.hash)?.[1]
if (route.hash) void router.replace({ path: route.path, hash: '' })

const token = ref(linked ?? '')
// The expiry of a token the server confirmed; null shows the token field.
const expiresAt = ref<string | null>(null)
const checking = ref(linked !== undefined)
const username = ref('')
const password = ref('')
const confirmation = ref('')
const busy = ref(false)
const error = ref('')
const form = ref<HTMLFormElement>()
// Restoring a backup replaces creating the administrator: the same token
// admits either, and the file and its passphrase stay in memory only.
const mode = ref<'create' | 'restore'>('create')
const backupFile = ref<File | null>(null)
const passphrase = ref('')
const restored = ref<RestoredBackup | null>(null)
// A restore that finished although its answer was lost.
const unconfirmed = ref(false)
const backupSize = computed(() =>
    backupFile.value
        ? `${formatNumber(Math.max(1, Math.round(backupFile.value.size / 1024)))} KiB`
        : '',
)
const now = ref(Date.now())
let timer: ReturnType<typeof setInterval> | undefined

const remaining = computed(() =>
    expiresAt.value
        ? Math.max(
              0,
              Math.ceil((Date.parse(expiresAt.value) - now.value) / 1000),
          )
        : 0,
)
const countdown = computed(
    () =>
        `${Math.floor(remaining.value / 60)}:${String(remaining.value % 60).padStart(2, '0')}`,
)

function forgetToken(message: string) {
    token.value = ''
    expiresAt.value = null
    error.value = message
}

async function setupComplete() {
    await auth.restore()
    await router.replace('/login')
}

async function check() {
    try {
        expiresAt.value = await authApi.checkSetupToken(token.value)
    } catch (cause) {
        if (cause instanceof AuthApiError && cause.code === 'SETUP_COMPLETE')
            await setupComplete()
        else forgetToken(authErrorMessage(cause))
    } finally {
        checking.value = false
    }
}

onMounted(() => {
    if (linked) void check()
    timer = setInterval(() => {
        now.value = Date.now()
        if (expiresAt.value && !remaining.value && !busy.value)
            forgetToken(t('auth.setup.expired'))
    }, 1000)
})
onBeforeUnmount(() => {
    clearInterval(timer)
    token.value = ''
    password.value = ''
    confirmation.value = ''
    passphrase.value = ''
    backupFile.value = null
})

// Whether the console has accounts now, after a restore without a clear
// answer.
async function restoreFinished() {
    try {
        const session = await authApi.session()
        // The server omits setupRequired once an account exists.
        return !('setupRequired' in session && session.setupRequired)
    } catch {
        return false
    }
}

function switchMode() {
    error.value = ''
    password.value = ''
    confirmation.value = ''
    passphrase.value = ''
    backupFile.value = null
    mode.value = mode.value === 'create' ? 'restore' : 'create'
}

function pickBackup(upload: UploadFile) {
    backupFile.value = upload.raw ?? null
    error.value = ''
}

async function restoreBackup() {
    if (busy.value || checking.value) return
    error.value = ''
    const value = token.value.trim()
    if (!value) {
        error.value = t('auth.setup.tokenRequired')
        return
    }
    if (!backupFile.value) {
        error.value = t('auth.setup.fileRequired')
        return
    }
    if (!passphrase.value) {
        error.value = t('auth.setup.passphraseRequired')
        return
    }
    if (backupFile.value.size > maxBackupSize) {
        error.value = authErrorMessage(new AuthApiError('BACKUP_TOO_LARGE'))
        return
    }
    busy.value = true
    let focus = ''
    try {
        const result = await backupApi.restore(
            value,
            passphrase.value,
            backupFile.value,
        )
        token.value = ''
        passphrase.value = ''
        backupFile.value = null
        expiresAt.value = null
        restored.value = result
    } catch (cause) {
        const code = cause instanceof AuthApiError ? cause.code : ''
        if (code === 'SETUP_COMPLETE') {
            await setupComplete()
            return
        }
        // Without a clear answer (a timeout, a lost connection, a server
        // error) the restore may still have finished: ask the server.
        if (code === 'SERVICE_UNAVAILABLE' && (await restoreFinished())) {
            token.value = ''
            passphrase.value = ''
            backupFile.value = null
            expiresAt.value = null
            unconfirmed.value = true
            return
        }
        if (code === 'SETUP_TOKEN_INVALID') {
            forgetToken(authErrorMessage(cause))
            focus = 'setup-token'
        } else {
            error.value = authErrorMessage(cause)
            if (code === 'BACKUP_PASSPHRASE_INVALID') passphrase.value = ''
            focus = code.startsWith('BACKUP_') ? 'setup-passphrase' : ''
        }
        shake(form.value, reduceMotion.value)
    } finally {
        busy.value = false
    }
    if (focus) {
        await nextTick()
        document.getElementById(focus)?.focus()
    }
}

async function submit() {
    if (busy.value || checking.value) return
    error.value = ''
    const value = token.value.trim()
    if (!value) {
        error.value = t('auth.setup.tokenRequired')
        return
    }
    if (!username.value.trim() || !password.value || !confirmation.value) {
        error.value = t('auth.setup.missingFields')
        return
    }
    if (password.value !== confirmation.value) {
        error.value = t('auth.setup.passwordMismatch')
        return
    }
    busy.value = true
    try {
        const session = await authApi.completeSetup(
            value,
            username.value.trim(),
            password.value,
        )
        token.value = ''
        password.value = ''
        confirmation.value = ''
        auth.accept(session)
        // Two-step verification is the next step for a new administrator.
        await enterConsole(() => router.replace('/settings/security'))
    } catch (cause) {
        if (cause instanceof AuthApiError && cause.code === 'SETUP_COMPLETE') {
            await setupComplete()
            return
        }
        if (
            cause instanceof AuthApiError &&
            cause.code === 'SETUP_TOKEN_INVALID'
        )
            forgetToken(authErrorMessage(cause))
        else error.value = authErrorMessage(cause)
        shake(form.value, reduceMotion.value)
    } finally {
        busy.value = false
        if (error.value) {
            await nextTick()
            document
                .getElementById(
                    expiresAt.value ? 'setup-username' : 'setup-token',
                )
                ?.focus()
        }
    }
}
</script>

<template>
    <template v-if="restored || unconfirmed">
        <p class="auth-step readout">{{ t('auth.setup.restoreStep') }}</p>
        <h1>{{ t('auth.setup.restoredTitle') }}</h1>
        <p v-if="unconfirmed" class="auth-description" role="status">
            {{ t('auth.setup.restoredUnconfirmed') }}
        </p>
        <I18nT
            v-else-if="restored"
            keypath="auth.setup.restored"
            tag="p"
            class="auth-description"
            role="status"
        >
            <template #date
                ><strong>{{
                    formatDateTime(restored?.createdAt ?? '')
                }}</strong></template
            >
        </I18nT>
        <I18nT keypath="auth.setup.restoredNote" tag="p" class="inline-note">
            <template #command><code>veilpost bind-domain</code></template>
        </I18nT>
        <ElButton
            class="form-submit"
            type="primary"
            size="large"
            @click="setupComplete"
            >{{ t('auth.setup.signIn') }}</ElButton
        >
    </template>
    <template v-else>
        <p class="auth-step readout">
            {{
                mode === 'create'
                    ? t('auth.setup.step')
                    : t('auth.setup.restoreStep')
            }}
        </p>
        <h1>
            {{
                mode === 'create'
                    ? t('auth.setup.title')
                    : t('auth.setup.restoreTitle')
            }}
        </h1>
        <p class="auth-description">
            {{
                mode === 'create'
                    ? t('auth.setup.description')
                    : t('auth.setup.restoreDescription')
            }}
        </p>
        <p v-if="checking" class="form-notice" role="status">
            {{ t('auth.setup.checking') }}
        </p>
        <I18nT
            v-else-if="expiresAt"
            keypath="auth.setup.remaining"
            tag="p"
            class="verification-window"
        >
            <template #time
                ><strong>{{ countdown }}</strong></template
            >
        </I18nT>
        <AuthFeedback :message="auth.serviceError" tone="notice" />
        <form
            ref="form"
            class="auth-form"
            :aria-busy="busy || checking"
            @submit.prevent="mode === 'create' ? submit() : restoreBackup()"
        >
            <div v-if="!expiresAt && !checking" class="form-field">
                <label for="setup-token">{{
                    t('auth.setup.tokenLabel')
                }}</label>
                <ElInput
                    id="setup-token"
                    v-model="token"
                    name="setup-token"
                    autocomplete="off"
                    autocapitalize="none"
                    :spellcheck="false"
                    maxlength="128"
                    aria-describedby="setup-token-help"
                    :disabled="busy"
                    required
                />
                <I18nT
                    id="setup-token-help"
                    keypath="auth.setup.tokenHelp"
                    tag="small"
                >
                    <template #command
                        ><code>{{ setupCommand }}</code></template
                    >
                </I18nT>
            </div>
            <template v-if="mode === 'create'">
                <div class="form-field">
                    <label for="setup-username">{{
                        t('auth.login.username')
                    }}</label>
                    <ElInput
                        id="setup-username"
                        v-model="username"
                        name="username"
                        autocomplete="username"
                        autocapitalize="none"
                        :spellcheck="false"
                        maxlength="64"
                        aria-describedby="setup-username-help"
                        :disabled="busy || checking"
                        required
                    />
                    <small id="setup-username-help">{{
                        t('auth.setup.usernameHelp')
                    }}</small>
                </div>
                <PasswordField
                    id="setup-password"
                    v-model="password"
                    autocomplete="new-password"
                    :help="t('auth.setup.passwordHelp')"
                    :disabled="busy || checking"
                />
                <PasswordField
                    id="setup-confirmation"
                    v-model="confirmation"
                    :label="t('auth.setup.confirmLabel')"
                    autocomplete="new-password"
                    :disabled="busy || checking"
                />
            </template>
            <template v-else>
                <div class="form-field">
                    <span id="setup-backup-label" class="field-label">{{
                        t('auth.setup.fileLabel')
                    }}</span>
                    <div class="backup-file">
                        <ElUpload
                            :auto-upload="false"
                            :show-file-list="false"
                            accept=".age,application/octet-stream"
                            :disabled="busy || checking"
                            :on-change="pickBackup"
                            aria-labelledby="setup-backup-label"
                            aria-describedby="setup-backup-help"
                        >
                            <ElButton :disabled="busy || checking">{{
                                t('auth.setup.chooseFile')
                            }}</ElButton>
                        </ElUpload>
                        <span
                            class="backup-file-name"
                            data-testid="backup-file"
                            >{{
                                backupFile
                                    ? `${backupFile.name} · ${backupSize}`
                                    : t('auth.setup.noFile')
                            }}</span
                        >
                    </div>
                    <small id="setup-backup-help">{{
                        t('auth.setup.fileHelp')
                    }}</small>
                </div>
                <PasswordField
                    id="setup-passphrase"
                    v-model="passphrase"
                    :label="t('auth.setup.passphraseLabel')"
                    autocomplete="off"
                    :disabled="busy || checking"
                />
            </template>
            <AuthFeedback id="setup-error" :message="error" />
            <ElButton
                class="form-submit"
                type="primary"
                size="large"
                native-type="submit"
                :loading="busy"
                :disabled="checking"
                >{{
                    mode === 'create'
                        ? busy
                            ? t('auth.setup.creating')
                            : t('auth.setup.submit')
                        : busy
                          ? t('auth.setup.restoring')
                          : t('auth.setup.restoreSubmit')
                }}</ElButton
            >
        </form>
        <div class="auth-alternatives">
            <ElButton link :disabled="busy" @click="switchMode">{{
                mode === 'create'
                    ? t('auth.setup.restoreInstead')
                    : t('auth.setup.createInstead')
            }}</ElButton>
            <ElButton link :disabled="busy" @click="router.replace('/login')">{{
                t('auth.setup.back')
            }}</ElButton>
        </div>
    </template>
</template>
