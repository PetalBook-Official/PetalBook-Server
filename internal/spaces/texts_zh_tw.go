// Written from texts_zh_cn.go by web/dev/zhTw of PetalBook Core: change that file or words.txt there, and run it again.

package spaces

import "strings"

const accountTitleZhTW = "你的 PetalBook 帳號資料"

var accountReadmeZhTW = strings.Join([]string{
	"中文",
	"----",
	"此壓縮檔包含伺服器儲存的與你的帳號有關的資料，不包含密碼、權杖的值、通行密鑰的金鑰或工作階段編號。",
	"  account.json        你的個人資料、電子郵件地址（及是否已驗證）、語言、已關聯的登入方式",
	"                      （提供者、你在該提供者的帳號名稱，以及提供者識別你所用的編號 subject id；絕不含權杖）、",
	"                      通行密鑰的名稱和日期，以及 API 權杖的名稱、權限和日期。",
	"  memberships.json    你所屬的組織及你的角色和所在的群組，以及你能存取的空間及你在其中的角色。",
	"                      你擁有的空間會被標出，並附有在應用程式中匯出該空間的網址：把它接在你存取 PetalBook 所用的網址之後",
	"                      （例如 https://notes.example.com + /settings/import?space=ID#space-export-title）。",
	"                      申請時你這次登入還沒有進入過的組織（要求用其單一登入的組織，或已停用的組織）只列出網址識別碼（slug），並標明 \"included\": false 及原因；",
	"                      其資料、群組、空間和通知都不在其中：請先登入該組織，再重新申請帳號資料，即可包含它。你收到的尚未處理的空間邀請也會列出。",
	"  notifications.json  你的通知。",
	"  todos.json          你的待辦事項及其提醒。位於你已無權閱讀的頁面上的待辦事項標為 lost，不含空間和頁面。",
	"  blocks.json         你封鎖的人及封鎖日期。此處不會說明是否有人封鎖了你。",
	"  sign-ins.json       你本人最近 90 天的登入和安全記錄：時間、方式、位址、瀏覽器和結果，以及你目前仍有效的工作階段。不含他人的記錄。",
	"空間的內容不在此壓縮檔中，請逐個匯出：開啟該空間的設定，進入「一般」，使用「匯出空間」。",
	"時間均為 UTC，格式為 RFC 3339。",
}, "\n")
