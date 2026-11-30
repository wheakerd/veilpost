import type { AuthMessages } from '../zh-CN/auth'

export default {
    layout: {
        footer: 'Authorized administrators only',
        entering: 'Entering the console…',
    },
    login: {
        title: 'Sign in to the console',
        expired: 'Your sign-in or verification has expired. Sign in again.',
        retry: 'Retry connection',
        setupRequired:
            'No administrator exists yet. Open the setup link that {command} prints in the terminal, or enter the token from it.',
        openSetup: 'Enter a setup token',
        recheck: 'I’ve created an account, check again',
        username: 'Username',
        missingCredentials: 'Enter your username and password.',
        connecting: 'Connecting…',
        signingIn: 'Signing in…',
        submit: 'Sign in',
        helpContact: 'Can’t sign in? Contact your console administrator',
    },
    setup: {
        step: 'First-time setup',
        title: 'Create the administrator',
        description:
            'This is the console’s first administrator account. You’re signed in when it’s created; then turn on two-step verification.',
        checking: 'Checking the setup link…',
        remaining: 'Setup link expires in {time}',
        expired:
            'This setup link has expired. The command waiting in the terminal has printed a new link; open it or paste its token.',
        tokenLabel: 'Setup token',
        tokenHelp:
            'Printed in the terminal by {command}; it works once and expires after 15 minutes',
        tokenRequired: 'Enter the setup token.',
        usernameHelp:
            '3–64 ASCII letters, digits, dots, underscores, or hyphens',
        passwordHelp: 'At least 12 characters',
        confirmLabel: 'Enter the password again',
        missingFields: 'Enter a username and the password twice.',
        passwordMismatch: 'The passwords don’t match.',
        creating: 'Creating…',
        submit: 'Create and sign in',
        back: 'Back to sign-in',
        restoreInstead: 'Restore from a backup instead',
        createInstead: 'Create a new administrator instead',
        restoreStep: 'Restore from a backup',
        restoreTitle: 'Restore the console from a backup',
        restoreDescription:
            'Load a backup made by another Veilpost console. Its accounts, settings, and secrets go into this new, empty console; then sign in with an account from the backup.',
        fileLabel: 'Backup file',
        chooseFile: 'Choose file',
        fileHelp:
            'The .age file downloaded from Backups on the Account security page, up to 64 MiB',
        noFile: 'No file chosen',
        passphraseLabel: 'Backup passphrase',
        fileRequired: 'Choose a backup file.',
        passphraseRequired: 'Enter the backup passphrase.',
        restoring: 'Restoring, keep this page open…',
        restoreSubmit: 'Restore backup',
        restoredTitle: 'Backup restored',
        restored:
            'The backup from {date} is restored. Sign in with an account and authenticator from that backup.',
        restoredUnconfirmed:
            'The console has accounts now, so the restore most likely finished. Sign in with an account from the backup.',
        restoredNote:
            'This installation keeps its access address; to bind a domain, run {command} again.',
        signIn: 'Go to sign-in',
    },
    verify: {
        step: 'One-time code',
        recoveryStep: 'Recovery code',
        title: 'Two-step verification',
        totpDescription:
            'Open your authenticator app and enter the current 6-digit code',
        recoveryDescription:
            'Enter a recovery code you haven’t used yet. Each code works only once.',
        remaining: 'Time left to verify: {time}',
        recoveryLabel: 'Recovery code',
        totpHelp:
            'Codes refresh every 30 seconds, and each code can be used only once',
        recoveryHelp:
            'Recovery codes are the backup codes you saved when you turned on two-step verification',
        recoveryRequired: 'Enter a recovery code.',
        passed: 'Verified, continuing…',
        verifying: 'Verifying…',
        submit: 'Verify and sign in',
        useRecovery: 'Use a recovery code',
        useAuthenticator: 'Use authenticator app',
        back: 'Back to sign-in',
    },
} satisfies AuthMessages
