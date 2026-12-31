// Written from texts_zh_cn.go by web/dev/zhTw of PetalBook Core: change that file or words.txt there, and run it again.

package api

import "petalbook.app/core/engine/locale"

var appAskZhTW = appAskTexts{lang: locale.ZhTW, title: "在 %s中繼續？",
	who:  "%[1]s要求在「%[2]s」（%[3]s）上使用 %[4]s 繼續。",
	only: "僅在你剛剛在此裝置的 PetalBook 應用程式中發起此操作時，才選擇「繼續」；否則請選擇「取消」。",
	yes:  "繼續", no: "取消", onward: "請稍候…", android: "PetalBook Android 版", desktop: "PetalBook 桌面版"}

var handoffZhTW = [8]string{"繼續", "以 %s（%s）進入 %s？", "以 %s（%s）繼續？", "此瀏覽器已在這裡以 %s（%s）登入。繼續會取代那個工作階段。", "保持 %s", "改用 %s 登入", "取消", "前往"}

var promptZhTW = promptTexts{
	summaryName: "總結一個頁面",
	summary: func(id, sc string) string {
		return "請總結頁面 " + id + "。先用 page_get（" + sc + `id "` + id + `"` + "）讀這個頁面；內文很長時，用傳回的 next 作為 offset 繼續讀，直到 next 為 null。" +
			"再用 page_backlinks（" + sc + `id "` + id + `"` + "）看哪些頁面連結到它。然後用幾句話概括這個頁面，並說明連結到它的頁面各自為什麼引用它。不要修改任何內容。"
	},
	dailyName: "今天的筆記",
	daily: func(today, space, sc string) string {
		return "在" + spaceName(space, "空間 ", "這個空間") + "的收件匣裡找今天（" + today + "）的頁面。先用 spaces_list 看這個空間的收件匣資料夾，" +
			"再用 pages_query（" + sc + `folder 為收件匣，createdFrom "` + today + `"` + "）找今天建立的頁面。找到了就用 page_get 讀出來給我看；" +
			"沒有就告訴我沒有，並說明可以用 page_create（" + sc + `folder 為收件匣，title "` + today + `"` + "）新增一個，等我同意後再建。"
	},
}
