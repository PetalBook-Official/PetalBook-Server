package oauth

import "petalbook.app/core/engine/locale"

var pageZhCN = pageTexts{lang: locale.ZhCN, title: "授权失败", nothing: "没有授予任何权限。可以关闭此页面。",
	noClientID: "请求中缺少 client_id。", redirect: "redirect_uri 不是该客户端注册过的地址。",
	request:       "客户端发来的请求不被此服务器接受。",
	clientUnknown: "该客户端没有在此服务器注册。", clientDetail: "无法使用该客户端：", detailClose: "。",
	endedTitle: "登录未完成", ended: "此登录已结束，或不是在 PetalBook 应用中发起的。请返回应用重新开始。"}
