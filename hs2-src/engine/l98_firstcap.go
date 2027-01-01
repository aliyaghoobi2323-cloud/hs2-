package engine

import "time"

// HS2_L98_FIRSTCAP_MS (سوی ایران؛ بی تغییر سیم؛ ۰ = خاموش): سقف آستانهٔ سکوت برای گشایش نخست.
//
// HS2_L627_FIRSTWAIT گشایش نخستی را که پشت نویسندهٔ یک لینک ساکت مانده جابه‌جا می‌کند، ولی سکوت را با سه برابر
// واپسین RTT پینگ می‌سنجد. پشت صف پر آن RTT چند ثانیه است، پس آستانه از ده ثانیه می‌گذرد و اتصال تازه تا آن‌گاه
// می‌ماند (lab/st98 A1: پینگ ۶٫۴ ثانیه، آستانه ۱۹٫۲، هشت گشایش ۱۹٫۸ ثانیه روی لینکی که درست پس از گزینش ساکت شد).
//
// با سقف، گشایشی که این اندازه در مرحلهٔ SYN مانده و لینکش در همین مدت چیزی نخوانده، گیرکرده است. مقصد همان
// شرط‌های l576Pick را دارد (شنیده‌شده و با تأیید تازه) و سرآیندی نرفته، پس مقصد دو بار باز نمی‌شود.
var l98FirstCap = time.Duration(envIntDefZero("HS2_L98_FIRSTCAP_MS", 0)) * time.Millisecond

func l98FirstStuck(mtr *linkMeter, nowc int64, pend time.Duration) bool {
	if l98FirstCap <= 0 || mtr == nil || pend < l98FirstCap {
		return false
	}
	rd, _, _ := mtr.marks()
	return rd != 0 && time.Duration(nowc-rd) >= l98FirstCap
}
