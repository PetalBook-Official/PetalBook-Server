// Written from texts_zh_cn.go by web/dev/zhTw of PetalBook Core: change that file or words.txt there, and run it again.

package oauth

import "petalbook.app/core/engine/locale"

var pageZhTW = pageTexts{lang: locale.ZhTW, title: "授權失敗", nothing: "沒有授予任何權限。可以關閉此頁面。",
	noClientID: "要求中缺少 client_id。", redirect: "redirect_uri 不是該用戶端註冊過的網址。",
	request:       "用戶端發來的要求不被此伺服器接受。",
	clientUnknown: "該用戶端沒有在此伺服器註冊。", clientDetail: "無法使用該用戶端：", detailClose: "。",
	endedTitle: "登入未完成", ended: "此登入已結束，或不是在 PetalBook 應用程式中發起的。請返回應用程式重新開始。"}
