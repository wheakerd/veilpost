const auth = {
    layout: {
        footer: '仅限授权管理员访问',
        entering: '正在进入控制台…',
    },
    login: {
        title: '登录控制台',
        expired: '登录或验证已过期，请重新登录。',
        retry: '重试连接',
        // {command} is rendered as code.
        setupRequired:
            '尚未创建管理员。请打开 {command} 在终端打印的初始化链接，或输入其中的令牌。',
        openSetup: '输入初始化令牌',
        recheck: '已创建账号，重新检查',
        username: '账号',
        missingCredentials: '请输入账号和密码。',
        connecting: '正在连接…',
        signingIn: '正在登录…',
        submit: '登录',
        helpContact: '无法登录时，请联系控制台管理员',
    },
    setup: {
        step: '首次初始化',
        title: '创建管理员',
        description:
            '这是控制台的第一个管理员账号。创建后会直接登录，接着请启用两步验证。',
        checking: '正在检查初始化链接…',
        // {time} is rendered in bold.
        remaining: '初始化链接剩余 {time}',
        expired:
            '初始化链接已过期。终端中等待的命令已打印新链接，请打开新链接或粘贴新令牌。',
        tokenLabel: '初始化令牌',
        // {command} is rendered as code.
        tokenHelp: '由 {command} 在终端打印，只能使用一次，15 分钟内有效',
        tokenRequired: '请输入初始化令牌。',
        usernameHelp: '3–64 位 ASCII 字母、数字、点、下划线或连字符',
        passwordHelp: '至少 12 个字符',
        confirmLabel: '再次输入密码',
        missingFields: '请填写账号和两次密码。',
        passwordMismatch: '两次输入的密码不一致。',
        creating: '正在创建…',
        submit: '创建并登录',
        back: '返回登录',
    },
    verify: {
        step: '动态验证码',
        recoveryStep: '恢复码',
        title: '两步验证',
        totpDescription: '打开验证器，输入当前的 6 位动态验证码',
        recoveryDescription:
            '输入一枚尚未使用的恢复码。每枚恢复码只能使用一次。',
        // {time} is rendered in bold.
        remaining: '本次验证剩余 {time}',
        recoveryLabel: '恢复码',
        totpHelp: '验证码每 30 秒更新，同一组验证码只能使用一次',
        recoveryHelp: '恢复码是启用两步验证时保存的备用凭据',
        recoveryRequired: '请输入恢复码。',
        passed: '验证通过，正在继续…',
        verifying: '正在验证…',
        submit: '验证并登录',
        useRecovery: '使用恢复码',
        useAuthenticator: '使用验证器',
        back: '返回账号登录',
    },
}

export type AuthMessages = typeof auth
export default auth
