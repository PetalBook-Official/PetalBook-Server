package dailyfetch

// jinrishiciCategories are the categories the service lists at
// https://v1.jinrishici.com/ (a first and a second level, as a path), those of
// them that answered with JSON when checked (make test-live-daily asks for one).
var jinrishiciCategories = optionValues(jinrishiciZhCN, jinrishiciZhTW, [][2]string{
	{"all", "All"}, {"shuqing", "Lyrical"}, {"siji", "Seasons"}, {"shanshui", "Landscape"}, {"tianqi", "Weather"},
	{"renwu", "People"}, {"rensheng", "Life"}, {"shenghuo", "Daily life"}, {"jieri", "Festivals"},
	{"dongwu", "Animals"}, {"zhiwu", "Plants"}, {"shiwu", "Food"}, {"shuqing/aiqing", ""}, {"shuqing/youqing", ""},
	{"shuqing/libie", ""}, {"shuqing/sinian", ""}, {"shuqing/sixiang", ""}, {"shuqing/shanggan", ""},
	{"shuqing/gudu", ""}, {"shuqing/guiyuan", ""}, {"shuqing/daowang", ""}, {"shuqing/huaigu", ""},
	{"shuqing/aiguo", ""}, {"shuqing/ganen", ""}, {"siji/chuntian", ""}, {"siji/xiatian", ""},
	{"siji/qiutian", ""}, {"siji/dongtian", ""}, {"shanshui/lushan", ""}, {"shanshui/taishan", ""},
	{"shanshui/jianghe", ""}, {"shanshui/changjiang", ""}, {"shanshui/huanghe", ""}, {"shanshui/xihu", ""},
	{"shanshui/pubu", ""}, {"tianqi/xieyun", ""}, {"tianqi/xieyu", ""}, {"tianqi/xiexue", ""},
	{"tianqi/caihong", ""}, {"tianqi/taiyang", ""}, {"tianqi/yueliang", ""}, {"tianqi/xingxing", ""},
	{"renwu/nvzi", ""}, {"renwu/fuqin", ""}, {"renwu/muqin", ""}, {"renwu/laoshi", ""}, {"renwu/ertong", ""},
	{"rensheng/lizhi", ""}, {"rensheng/zheli", ""}, {"rensheng/shiguang", ""}, {"rensheng/mengxiang", ""},
	{"rensheng/dushu", ""}, {"rensheng/zhanzheng", ""}, {"shenghuo/xiangcun", ""}, {"shenghuo/biansai", ""},
	{"shenghuo/xieqiao", ""}, {"jieri/chunjie", ""}, {"jieri/yuanxiaojie", ""}, {"jieri/hanshijie", ""},
	{"jieri/duanwujie", ""}, {"jieri/qixijie", ""}, {"jieri/zhongqiujie", ""}, {"jieri/chongyangjie", ""},
	{"dongwu/xieniao", ""}, {"dongwu/xiemao", ""}, {"zhiwu/meihua", ""}, {"zhiwu/lihua", ""},
	{"zhiwu/taohua", ""}, {"zhiwu/hehua", ""}, {"zhiwu/juhua", ""}, {"zhiwu/liushu", ""}, {"zhiwu/yezi", ""},
	{"zhiwu/zhuzi", ""}, {"shiwu/xiejiu", ""}, {"shiwu/lizhi", ""},
})
