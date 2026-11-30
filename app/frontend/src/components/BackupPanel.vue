<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, ref, useId } from 'vue'
import { useI18n } from 'vue-i18n'
import Archive from '~icons/lucide/archive'
import PasswordField from '@/components/PasswordField.vue'
import Reveal from '@/components/Reveal.vue'
import AuthFeedback from '@/components/AuthFeedback.vue'
import DisabledReason from '@/components/DisabledReason.vue'
import DiscardPrompt from '@/components/DiscardPrompt.vue'
import { AuthApiError, authErrorMessage } from '@/api/auth'
import { backupApi, saveFile } from '@/api/backups'
import { useAuthStore } from '@/stores/auth'
import { useSessionExpiry } from '@/composables/useSessionExpiry'
import { useDiscardGuard } from '@/composables/useDiscardGuard'

// Creating a backup needs the current password and an authenticator code,
// so the panel asks for two-step verification first and offers to start it.
const emit = defineEmits<{ enableTwoFactor: [] }>()
const id = useId()
const fieldId = (name: string) => `${id}-${name}`
const { t } = useI18n()
const auth = useAuthStore()
const redirectIfExpired = useSessionExpiry()
const twoFactor = computed(() => auth.user?.twoFactorEnabled ?? false)
const editing = ref(false)
const password = ref('')
const code = ref('')
const passphrase = ref('')
const confirmation = ref('')
const busy = ref(false)
const error = ref('')
const notice = ref('')
defineExpose({ busy })

function clearFields() {
    password.value = ''
    code.value = ''
    passphrase.value = ''
    confirmation.value = ''
}

function close() {
    clearFields()
    editing.value = false
    error.value = ''
}

const { confirming, request, keep, discard } = useDiscardGuard({
    open: () => editing.value && 'backup',
    signature: () =>
        [password.value, code.value, passphrase.value, confirmation.value]
            .map((value) => value !== '')
            .join('|'),
    close,
})

async function open() {
    close()
    notice.value = ''
    editing.value = true
    await nextTick()
    document.getElementById(fieldId('password'))?.focus()
}

onBeforeUnmount(clearFields)

async function submit() {
    if (busy.value) return
    error.value = ''
    const value = code.value.replace(/\s/g, '')
    if (!password.value || !value || !passphrase.value || !confirmation.value) {
        error.value = t('security.backup.missing')
        return
    }
    if (passphrase.value !== confirmation.value) {
        error.value = t('security.backup.mismatch')
        return
    }
    busy.value = true
    let focus = ''
    try {
        const created = await backupApi.create(
            password.value,
            value,
            passphrase.value,
        )
        close()
        saveFile(created)
        notice.value = t('security.backup.downloaded', {
            name: created.filename,
        })
    } catch (cause) {
        if (await redirectIfExpired(cause, clearFields)) return
        error.value = authErrorMessage(cause)
        const failed = cause instanceof AuthApiError ? cause.code : ''
        if (failed === 'INVALID_PASSWORD') {
            password.value = ''
            focus = 'password'
        } else if (failed === 'INVALID_CODE') {
            code.value = ''
            focus = 'code'
        } else if (failed === 'WEAK_PASSPHRASE') {
            passphrase.value = ''
            confirmation.value = ''
            focus = 'passphrase'
        } else if (failed === 'TWO_FACTOR_REQUIRED') {
            // Two-step verification was turned off elsewhere: keep the
            // message, close the form, and read the account state again.
            const message = error.value
            close()
            error.value = message
            void auth.restore()
        }
    } finally {
        busy.value = false
    }
    if (focus) {
        await nextTick()
        document.getElementById(fieldId(focus))?.focus()
    }
}
</script>

<template>
    <section
        class="plain-panel security-panel"
        :aria-labelledby="fieldId('title')"
    >
        <div class="setting-heading">
            <div class="security-heading">
                <span class="security-icon"
                    ><Archive aria-hidden="true"
                /></span>
                <div>
                    <h2 :id="fieldId('title')">
                        {{ t('security.backup.title') }}
                    </h2>
                    <p>{{ t('security.backup.description') }}</p>
                </div>
            </div>
            <DisabledReason
                v-if="!editing"
                :reason="!twoFactor && t('security.backup.needsTwoFactor')"
            >
                <ElButton :disabled="!twoFactor" @click="open">{{
                    t('security.backup.create')
                }}</ElButton>
            </DisabledReason>
        </div>
        <p v-if="!twoFactor" class="inline-note backup-requirement">
            {{ t('security.backup.needsTwoFactor') }}
            <ElButton link type="primary" @click="emit('enableTwoFactor')">{{
                t('security.backup.enableTwoFactor')
            }}</ElButton>
        </p>
        <Reveal>
            <form
                v-if="editing && twoFactor"
                class="security-form auth-form"
                :aria-busy="busy"
                @keydown.esc.stop="request"
                @submit.prevent="submit"
            >
                <div class="backup-warning">
                    <span class="hazard-strip" aria-hidden="true" />
                    <p>{{ t('security.backup.warning') }}</p>
                    <p>{{ t('security.backup.notIncluded') }}</p>
                </div>
                <PasswordField
                    :id="fieldId('password')"
                    v-model="password"
                    :label="t('common.password.current')"
                    :disabled="busy"
                />
                <div class="form-field">
                    <label :for="fieldId('code')">{{
                        t('common.code.label')
                    }}</label><ElInput
                        :id="fieldId('code')"
                        v-model="code"
                        type="text"
                        inputmode="numeric"
                        autocomplete="one-time-code"
                        maxlength="12"
                        required
                        :disabled="busy"
                    />
                </div>
                <PasswordField
                    :id="fieldId('passphrase')"
                    v-model="passphrase"
                    :label="t('security.backup.passphrase')"
                    autocomplete="new-password"
                    :disabled="busy"
                />
                <PasswordField
                    :id="fieldId('confirmation')"
                    v-model="confirmation"
                    :label="t('security.backup.passphraseConfirm')"
                    autocomplete="new-password"
                    :disabled="busy"
                />
                <p class="field-hint">
                    {{ t('security.backup.passphraseHint') }}
                </p>
                <div v-if="!confirming" class="form-actions">
                    <ElButton
                        type="primary"
                        native-type="submit"
                        :loading="busy"
                        >{{
                            busy
                                ? t('security.backup.creating')
                                : t('security.backup.submit')
                        }}</ElButton><ElButton
                        :disabled="busy"
                        @click="request"
                        >{{ t('common.actions.cancel') }}</ElButton
                    >
                </div>
                <DiscardPrompt v-else @keep="keep" @discard="discard" />
            </form>
        </Reveal>
        <AuthFeedback :message="error" class="security-feedback" />
        <AuthFeedback
            :message="notice"
            tone="notice"
            class="security-feedback"
        />
    </section>
</template>
