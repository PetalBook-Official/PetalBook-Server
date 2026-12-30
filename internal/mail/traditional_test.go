package mail

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// simplified are characters of the Simplified Chinese texts that Traditional Chinese writes otherwise; those it
// uses too (台, 后, 干, 里, 只 and the like) are not listed.
const simplified = "万与专业东丢两严个临为举么义乌乐习乡书买争产亲仅从仓仪们众优会伞传伤体侧储儿兰关内册写军农冲决况减凭击则刚创删别剑剧办务动励劳势区医协单卫却厂厅历压厨参双发变叶号吗听启员响哑喷团园围国图圆圣场坏块坚墙声处备复够头夹奖娱婴学宝实宠审宫宽对导将尔尝尽层属币师帐帜带帮广庆庐库应废开异弃张弹强归当录彻征径怀态总恶悬惊戏战户执扩扫扬扰护报担拥拦择损换摄数斗断无旧时昵显暂机权条来构栀标栏树样档桥梦检楼横樱欢残毕气汇汉汤没泄洁浅测浏浓渐温游滚滞满滤灯灵点烧热爱状独猫环现电画疗监盖盗盘着矿码础确碍礼离种积称稳竖笔筛签简类紧红约级纬纯纳纸纹线练组细织终经绑结绕绘给络绝统继绪续维绿缀缆缓编缩网职联胁胶脉脑脚腊腾艺节苏苹范荐荣荧药获萝营蓝虫蛰蜗补衬装见观规视览觉誉计订认讨让议讯记讲许论设访证评识诈诉诊词译试诗话诞询该详语误说请读课谁调谜谨谱负财责败账货购贴贵费资赏赖赠趋跃车轨转轮软轴轻轼载较辈辑输辞边达迁过运还这进远违连迟迹适选递遗邮邻采释针钉钞钟钢钥钮钱钻铁铃铅铛铲银铺链销锁锅错锚锤锥键镐镜长门闪闭问闲间闹闺闻阅队阳阴际险随隐雾静页顶项顺须顾预领频题颜额风飞饪饭饮饼馆馈驻验骑骚骤髅鱼鸟鸡麦黄齐齿龙龟"

func checkTraditional(t *testing.T, what, text string) {
	t.Helper()
	// A language is named in itself.
	text = strings.ReplaceAll(text, "简体中文", "")
	if i := strings.IndexAny(text, simplified); i >= 0 {
		t.Errorf("%s: Simplified Chinese at %.60q", what, text[i:])
	}
}

// Every kind of message in zh-TW, and in zh-HK which reads it, has no Simplified character.
func TestTraditionalMessagesHaveNoSimplifiedCharacter(t *testing.T) {
	t.Parallel()
	whats := []string{"", NoticePasswordChanged, NoticePasskeyAdded, NoticePasskeyRemoved, NoticeSignInLinked, NoticeSignInUnlinked,
		NoticeTokenCreated, NoticeGrantApproved, "sso_only_off", "provider_disabled", "provider_deleted", "sign_in_off", "last_admin", "last_org_admin", "needs_heir"}
	full := sampleVars()
	full.Register, full.Replaces = true, true
	full.Todo.More, full.Todo.Items[0].PageGone = 2, true
	for _, lang := range []string{"zh-TW", "zh-HK"} {
		for _, kind := range Kinds {
			for _, what := range whats {
				for _, quota := range quotas {
					for _, scope := range []string{"person", "tenant"} {
						v := full
						v.What, v.Quota, v.Scope = what, quota, scope
						m := Render(kind, lang, v)
						checkTraditional(t, lang+" "+kind+" "+what, m.Subject+"\n"+m.Text)
						if t.Failed() {
							return
						}
					}
				}
			}
		}
	}
}

// Nor has any other text of this server that was written from the Simplified ones.
func TestTraditionalFilesHaveNoSimplifiedCharacter(t *testing.T) {
	t.Parallel()
	found := 0
	err := filepath.WalkDir("..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !strings.HasSuffix(path, "_zh_tw.go") && d.Name() != "zh-TW.json" && filepath.Base(filepath.Dir(path)) != "zh-TW" {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		found++
		checkTraditional(t, path, string(data))
		return nil
	})
	if err != nil || found < 16 {
		t.Fatalf("%d files: %v", found, err)
	}
}
