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
})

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
    <p class="auth-step readout">{{ t('auth.setup.step') }}</p>
    <h1>{{ t('auth.setup.title') }}</h1>
    <p class="auth-description">{{ t('auth.setup.description') }}</p>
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
        @submit.prevent="submit"
    >
        <div v-if="!expiresAt && !checking" class="form-field">
            <label for="setup-token">{{ t('auth.setup.tokenLabel') }}</label>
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
        <div class="form-field">
            <label for="setup-username">{{ t('auth.login.username') }}</label>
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
        <AuthFeedback id="setup-error" :message="error" />
        <ElButton
            class="form-submit"
            type="primary"
            size="large"
            native-type="submit"
            :loading="busy"
            :disabled="checking"
            >{{
                busy ? t('auth.setup.creating') : t('auth.setup.submit')
            }}</ElButton
        >
    </form>
    <div class="auth-alternatives">
        <ElButton link :disabled="busy" @click="router.replace('/login')">{{
            t('auth.setup.back')
        }}</ElButton>
    </div>
</template>
