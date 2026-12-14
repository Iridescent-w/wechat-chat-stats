package main

import "math"

var stopWords = map[string]bool{
	"的": true, "了": true, "是": true, "我": true, "你": true, "他": true, "她": true, "它": true, "们": true, "在": true,
	"有": true, "就": true, "都": true, "也": true, "很": true, "说": true, "会": true, "能": true, "要": true, "想": true,
	"看": true, "去": true, "来": true, "和": true, "跟": true, "与": true, "这": true, "那": true, "吧": true, "啊": true,
	"吗": true, "呢": true, "哈": true, "哦": true, "嗯": true, "呀": true, "嘛": true, "啦": true, "不": true, "没": true,
	"么": true, "个": true, "人": true, "上": true, "下": true, "中": true, "大": true, "小": true, "好": true, "还": true,
	"又": true, "再": true, "可": true, "以": true, "过": true, "给": true, "对": true, "把": true, "被": true, "让": true,
	"从": true, "向": true, "于": true, "为": true, "而": true, "则": true, "或": true, "及": true, "但": true, "因为": true,
	"所以": true, "如果": true, "虽然": true, "但是": true, "只是": true, "不过": true, "然后": true, "现在": true, "什么": true, "怎么": true,
	"为什么": true, "时候": true, "自己": true, "知道": true, "觉得": true, "感觉": true, "这样": true, "那样": true, "这个": true, "那个": true,
	"一个": true, "一下": true, "一点": true, "有点": true, "真的": true, "没有": true, "不是": true, "是吗": true, "好的": true, "可以": true,
	"行吧": true, "哈哈": true, "哈哈哈": true, "哈哈哈哈": true, "ok": true, "OK": true, "嗯嗯": true,
}

func round1(f float64) float64 {
	return math.Round(f*10) / 10
}
