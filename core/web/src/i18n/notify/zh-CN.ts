// The words of the notification centre. The sentence of a notification is written here, in the person's language, from
// the facts the server stored (the server keeps no prose).
export const notifyZhCN = {
  bell: {
    label: '通知',
    unread: (n: number) => (n >= 100 ? '通知，99 条以上未读' : `通知，${n} 条未读`),
    count: (n: number) => (n >= 100 ? '99+' : String(n)),
  },
  title: '通知',
  markAll: '全部标为已读',
  viewAll: '查看全部通知 →',
  back: '返回',
  empty: '没有新通知',
  emptyHelp: '空间里有问题、有人把你加进空间、同步出了毛病时，会在这里告诉你。',
  emptyUnread: '没有未读的通知',
  emptyKind: '这一类还没有通知',
  loadFailed: '读不到通知。',
  retry: '重试',
  more: '显示更早的',
  loading: '加载中…',
  filterLabel: '按类型筛选',
  filters: {
    all: '全部',
    unread: '未读',
    problems: '问题',
    invite: '邀请',
    mention: '提到我',
    sync: '同步',
    todo: '提醒',
    space_taken_over: '空间被接管',
    space_transferred: '空间被转让',
    space_refetched: '空间被重新拉取',
    account_changed: '账号变更',
    password_set: '密码',
    email_released: '邮箱',
    viewed_as: '以你的身份查看',
    link_reauth: '关联账号',
    domain_lapsed: '邮箱域名',
    join_requested: '加入申请',
    emergency_signin: '应急进入',
    emergency_unready: '应急账号不可用',
    emergency_action: '应急进入后的改动',
    join_approved: '已加入',
  },
  unreadMark: '未读',
  moreProblems: (n: number) => `还有 ${n} 个空间有问题。`,
  ongoing: '仍未解决',
  markRead: '标为已读',
  historyHelp: '这里能看到更早的通知。已读的通知保留 30 天，所有通知最多保留半年。',
  items: {
    unknown: '一条通知',
    problems: {
      title: (space: string, n: number) => `「${space}」有 ${n} 个问题`,
      body: (what: string) => `${what}。点开去修。`,
      kinds: {
        no_id: (n: number) => `${n} 个文件没有 id`,
        duplicate_id: (n: number) => `${n} 个页面的 id 重复了`,
        bad_header: (n: number) => `${n} 页的头部写错了`,
        type_mismatch: (n: number) => `${n} 个字段的值和类型对不上`,
        not_in_type: (n: number) => `${n} 个字段不在类型里`,
        broken_link: (n: number) => `${n} 个链接断了`,
        missing_asset: (n: number) => `${n} 个附件找不到`,
        duplicate_title: (n: number) => `${n} 个标题重复了`,
      },
      join: '，',
    },
    invite: {
      title: (by: string, space: string) => `${by}把你加入了「${space}」`,
      titleNoName: (space: string) => `你被加入了「${space}」`,
      body: (role: string) => `你在里面是${role}。点开就能进去。`,
      roles: { owner: '所有者', editor: '编辑者', viewer: '查看者' },
    },
    sync: {
      failedTitle: (space: string) => `「${space}」的同步出了问题`,
      okTitle: (space: string) => `「${space}」的同步恢复了`,
      okBody: '连接恢复了，积压的修改会继续推送。',
      failedBody: {
        auth: '远端不认现在的授权，需要重新连接。',
        hostkey: '远端服务器的主机密钥变了，要你确认。',
        clone: '远端的仓库打不开，检查地址和权限。',
        rewritten: '远端的历史被改写了，要你来决定接受还是保留。',
        connection_expired: 'GitHub 授权过期了，要重新连接。',
        connection_missing: '同步用的连接没有了，请换一个连接。',
        fallback: '连接远端时出了错。点开看详情。',
      },
    },
    mention: { title: '有人提到了你', body: '点开去看。' },
    todo: { title: '待办提醒', body: '点开去看。' },
    accountChanged: {
      title: (by: string) => (by ? `${by} 修改了你的账号` : '你的账号被修改了'),
      body: (fields: string) => `改动的内容：${fields}。打开个人资料查看。`,
      fields: { name: '姓名', username: '用户名', email: '邮箱', emailVerified: '邮箱验证状态' },
      join: '、',
    },
    passwordSet: {
      title: (by: string) => (by ? `${by} 为你设置了临时密码` : '你的临时密码已设置'),
      body: '你已在所有设备上退出登录。请用它登录，然后设置你自己的密码。',
    },
    emailReleased: {
      title: (email: string) => `你的邮箱“${email}”已转给另一个账号`,
      body: '这个邮箱还没有验证，而另一个人证明了它是自己的。请在个人资料里设置你自己的邮箱。',
    },
    linkReauth: {
      title: (name: string) => `请重新连接你的 ${name} 账号`,
      body: (login: string) =>
        login
          ? `${login} 的授权无法续期：访问已被撤销或已到期。通过它同步的空间会等你重新连接后再继续。`
          : '授权已被撤销或已到期。通过它同步的空间会等你重新连接后再继续。',
    },
    domainLapsed: {
      title: (domain: string) => `${domain} 已不再处于已验证状态`,
      body: (since: string) =>
        since
          ? `从 ${since} 起就找不到它的 DNS 记录，认领已失效。请生成新的验证码，重新发布记录并检查。`
          : '连续 7 天找不到它的 DNS 记录，认领已失效。请生成新的验证码，重新发布记录并检查。',
    },
    emergencySignin: {
      title: (name: string) => `${name} 用应急账号进入了组织`,
      body: (until: string) =>
        `绕过了单点登录：这次进入只能使用组织的管理功能，到 ${until} 为止。如果这没有经过同意，请检查组织的成员和设置。`,
    },
    emergencyUnready: {
      title: (name: string) => `${name} 不再是可用的应急账号`,
      body: '对方原本是唯一能用的应急账号，而这个组织要求单点登录：身份提供方出问题时，没有人能进来。请指定另一个应急账号，或者请对方重新添加通行密钥。',
    },
    emergencyAction: {
      title: (name: string) => `${name} 在应急进入时改了登录方式`,
      body: (what: string) =>
        `${what}。要求单点登录时，应急进入只有一小时、只能使用管理功能；这个改动让这个限制不再起作用。如果这没有经过同意，请检查登录设置。`,
      what: {
        sso_only_off: '关闭了「只许单点登录」',
        provider_disabled: '停用了一个登录方式',
        provider_deleted: '删除了一个登录方式',
        sign_in_off: '一项改动使单点登录无法再登录任何人',
      } as Record<string, string>,
    },
    joinRequested: {
      title: (name: string) => `${name} 申请加入`,
      body: (domain: string) => `对方用 ${domain} 的邮箱注册。请到组织的登录设置里批准或拒绝。`,
    },
    joinApproved: {
      title: (tenant: string) => `欢迎加入 ${tenant}`,
      body: (by: string) => (by ? `${by} 批准了你的加入申请。` : '你的加入申请已获批准。'),
      byDomain: (domain: string) => `你已验证的 ${domain} 邮箱地址让你加入了它。`,
    },
    viewedAs: {
      title: (by: string) => (by ? `${by} 以你的身份查看了应用` : '管理员以你的身份查看了应用'),
      body: (reason: string) => (reason ? `只读，没有改动任何内容。原因：${reason}` : '只读，没有改动任何内容。'),
    },
    takeover: {
      takenTitle: (by: string, space: string) => `${by} 接管了「${space}」`,
      transferredTitle: (by: string, space: string) => `${by} 转让了「${space}」`,
      body: (reason: string) => (reason ? `你现在是它的编辑者。原因：${reason}` : '你现在是它的编辑者。'),
    },
    refetched: {
      title: (space: string) => `「${space}」已从远程仓库重新拉取`,
      nothing: '服务器上它的仓库丢失了。空间已恢复成远程仓库里的样子，没有剩下需要另外保存的内容。',
      lost: '服务器上它的仓库丢失了。空间已恢复成远程仓库里的样子。',
      unkept: (n: number) => `残留目录里有 ${n} 项无法读取，仍留在服务器上的一个文件夹里。请联系管理员查看。`,
      kept: (files: number) =>
        `服务器上它的仓库丢失了。空间已恢复成远程仓库里的样子。残留目录里找到的 ${files} 个文件只保存在服务器上，没有推送，也不在空间里。请联系管理员查看。`,
    },
  },
  browser: {
    heading: '浏览器通知',
    help: '开着 PetalBook 的标签页时，有新的通知，浏览器会弹出一条提示。没有打开页面时不会弹（那需要推送服务，以后再做）。',
    switch: '在这个浏览器里弹出通知',
    on: '已开启',
    off: '没有开启',
    denied: '浏览器拒绝了通知。在地址栏旁边的站点设置里允许通知后，再回来打开。',
    unsupported: '这个浏览器不支持网页通知。',
    insecure: '网页通知只能在 https 或 localhost 下使用。',
    pre: {
      title: '开启浏览器通知？',
      body: '点「继续」后，浏览器会问你是否允许 PetalBook 发通知。只在这个浏览器里生效，随时可以在这里关掉。',
      continue: '继续',
      cancel: '以后再说',
    },
    granted: '浏览器通知已开启',
    count: (n: number) => `你有 ${n} 条新通知`,
    details: '通知里显示具体内容',
    detailsHelp: '关掉时，提示只说有几条新通知，不在屏幕上显示空间名和人名。',
  },
}
