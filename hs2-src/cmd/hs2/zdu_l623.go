package main

import (
	"os"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
)

// l623 HS2_L623_ABORTRST (هر دو سو، بی تغییر سیم؛ ‎=0 خاموش): پروسهٔ کهنه که در میان
// تخلیه جانشینش می‌میرد (از جمله systemctl stop یا restart در میان تخلیه)، با
// drainAbort بیرون می‌رود. این راه نه از توقف l603 می‌گذشت و نه از پایان تخلیهٔ l618،
// پس هسته سوکت‌ها را می‌بست: FIN، و مقصد بارگذاری نیمه‌کاره را کامل می‌پنداشت
// (lab1: ‏۲۰ از ۲۰). اکنون همان علامت‌گذاری پایان تخلیه پیش از خروج اجرا می‌شود.
var l623AbortRstOn = os.Getenv("HS2_L623_ABORTRST") != "0"

func l623AbortRst() string {
	if !l623AbortRstOn {
		return ""
	}
	return engine.ZDUDrainExit()
}
