import type { AuthMessages } from '../zh-CN/auth'

export default {
    layout: {
        footer: '僅限授權管理員存取',
        entering: '正在進入控制台…',
    },
    login: {
        title: '登入控制台',
        expired: '登入或驗證已逾時，請重新登入。',
        retry: '重試連線',
        setupRequired:
            '尚未建立管理員。請開啟 {command} 在終端機印出的初始化連結，或輸入其中的權杖。',
        openSetup: '輸入初始化權杖',
        recheck: '已建立帳號，重新檢查',
        username: '帳號',
        missingCredentials: '請輸入帳號和密碼。',
        connecting: '正在連線…',
        signingIn: '正在登入…',
        submit: '登入',
        helpContact: '無法登入時，請聯絡控制台管理員',
    },
    setup: {
        step: '首次初始化',
        title: '建立管理員',
        description:
            '這是控制台的第一個管理員帳號。建立後會直接登入，接著請啟用兩步驟驗證。',
        checking: '正在檢查初始化連結…',
        remaining: '初始化連結剩餘 {time}',
        expired:
            '初始化連結已逾時。終端機中等待的指令已印出新連結，請開啟新連結或貼上新權杖。',
        tokenLabel: '初始化權杖',
        tokenHelp: '由 {command} 在終端機印出，只能使用一次，15 分鐘內有效',
        tokenRequired: '請輸入初始化權杖。',
        usernameHelp: '3–64 個 ASCII 字母、數字、句點、底線或連字號',
        passwordHelp: '至少 12 個字元',
        confirmLabel: '再次輸入密碼',
        missingFields: '請填寫帳號和兩次密碼。',
        passwordMismatch: '兩次輸入的密碼不一致。',
        creating: '正在建立…',
        submit: '建立並登入',
        back: '返回登入',
    },
    verify: {
        step: '動態驗證碼',
        recoveryStep: '復原碼',
        title: '兩步驟驗證',
        totpDescription: '開啟驗證器，輸入目前的 6 位數動態驗證碼',
        recoveryDescription:
            '輸入一組尚未使用的復原碼。每組復原碼只能使用一次。',
        remaining: '本次驗證剩餘 {time}',
        recoveryLabel: '復原碼',
        totpHelp: '驗證碼每 30 秒更新一次，同一組驗證碼只能使用一次',
        recoveryHelp: '復原碼是啟用兩步驟驗證時儲存的備用憑證',
        recoveryRequired: '請輸入復原碼。',
        passed: '驗證通過，正在繼續…',
        verifying: '正在驗證…',
        submit: '驗證並登入',
        useRecovery: '使用復原碼',
        useAuthenticator: '使用驗證器',
        back: '返回帳號登入',
    },
} satisfies AuthMessages
