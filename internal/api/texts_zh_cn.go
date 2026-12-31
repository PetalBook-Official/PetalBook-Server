package api

import "petalbook.app/core/engine/locale"

var appAskZhCN = appAskTexts{lang: locale.ZhCN, title: "在 %s中继续？",
	who:  "%[1]s请求在“%[2]s”（%[3]s）上使用 %[4]s 继续。",
	only: "仅当你刚刚在此设备的 PetalBook 应用中发起此操作时，才选择“继续”；否则请选择“取消”。",
	yes:  "继续", no: "取消", onward: "请稍候…", android: "PetalBook Android 版", desktop: "PetalBook 桌面版"}

var handoffZhCN = [8]string{"继续", "以 %s（%s）进入 %s？", "以 %s（%s）继续？", "此浏览器已在这里以 %s（%s）登录。继续会替换那个会话。", "保持 %s", "改用 %s 登录", "取消", "前往"}

var promptZhCN = promptTexts{
	summaryName: "总结一个页面",
	summary: func(id, sc string) string {
		return "请总结页面 " + id + "。先用 page_get（" + sc + `id "` + id + `"` + "）读这个页面；正文很长时，用返回的 next 作为 offset 继续读，直到 next 为 null。" +
			"再用 page_backlinks（" + sc + `id "` + id + `"` + "）看哪些页面链接到它。然后用几句话概括这个页面，并说明链接到它的页面各自为什么引用它。不要修改任何内容。"
	},
	dailyName: "今天的笔记",
	daily: func(today, space, sc string) string {
		return "在" + spaceName(space, "空间 ", "这个空间") + "的收件箱里找今天（" + today + "）的页面。先用 spaces_list 看这个空间的收件箱文件夹，" +
			"再用 pages_query（" + sc + `folder 为收件箱，createdFrom "` + today + `"` + "）找今天建立的页面。找到了就用 page_get 读出来给我看；" +
			"没有就告诉我没有，并说明可以用 page_create（" + sc + `folder 为收件箱，title "` + today + `"` + "）新建一个，等我同意后再建。"
	},
}
