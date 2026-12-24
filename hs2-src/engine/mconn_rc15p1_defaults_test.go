package engine

import (
	"os"
	"testing"
	"time"

	"github.com/xtaci/smux"
)

// rc15p1Snap holds the rc15.1 keys as the package init left them (this file
// sorts after mconn_l47*/mconn_l48*, so its init runs after theirs), before
// any test toggles them.
var rc15p1Snap map[string]bool

func init() {
	rc15p1Snap = map[string]bool{
		"STICK": l480Stick.Load(), "LIVEPICK": l480LivePick.Load(), "NEWPICK": l480NewPick.Load(),
		"FASTOPEN": l478FastOpen.Load(), "TAILRES": l477TailRes.Load(), "PAIRSK": l480dPairSk.Load(),
		"CALLOPEN": l485CallOpen.Load(), "FRESHBACK": l488FreshBack.Load(),
		"L491KEEP": l491Keep.Load(), "L491HEDGE": l491HedgeApart.Load(), "L491CALL": l491CallApart.Load(),
		"B274LOOP": l495B274Loop.Load(), "ACKSKIP": l495AckSkip.Load(),
		"CALLPEND": l480dCallPendOn.Load(), "CALLLIVE": l480dCallLiveOn.Load(),
		"JOINRES": l476JoinRes.Load(), "JOINPRIM": l476JoinPrim.Load(),
		"UPDCALL": l496Call, "WAITMS1000": l499WaitNs.Load() == int64(time.Second),
		"FIRSTRESCUE": l499FirstRescueOn.Load(), "DARKLIVE": l498DarkLive.Load(),
		"PINGSIL": l500PingSil.Load(), "SAFEMOVE": l493SafeMove,
		"FRESHPICK": l497On.Load(), "DUPHOLD": l493DupHold, "JOINFRESH": l493JoinFresh,
		"JOINTGT": l493JoinTgt, "SLOWPRI": l493SlowPri, "RXSTALL": l493On.Load(),
		"XS": l493Xs != 0, "XSDARK": l493XsDark, "HARD": l493Hard != 0,
		"TOMB": l502TombOn.Load(), "TOMBCOUNT": l502TombCount.Load(),
		"EARLY": l502On.Load(), "REPLAY": l502Replay.Load(), "FIRSTBYTE": l501On.Load(),
		"L501MS400": l501After == 400*time.Millisecond, "L501WIN800": l501Win == 800*time.Millisecond,
		"L507HEDGE": l507On.Load(), "CUTIDLE30": l509CutIdle.Load() == int64(30*time.Second),
		"IDLEMOVE": l511On.Load(), "L511PS500": l511PerSec == 500, "JRNARROW": l505Narrow.Load(),
		"SAMEPATH": l512Same.Load(), "L512FRESH300": l512Fresh == 300*time.Millisecond,
		"ALLDARK": l512AllDark.Load(), "LIVEOPEN": l512LiveOpen.Load(), "UPGDIAG": l513UpgDiag.Load(),
		"RETIRESAFE": retireSafeOn, "RSQUIET3000": retireSafeQuiet == 3*time.Second,
		"HEDGEFAST": lbHedgeFast, "H8ADAPT": l514H8Adapt, "H8AMAX40": h8aMax == 40*time.Millisecond,
		"CALLDIV": l517Div.Load(), "SPARECAP": l522SpareCap.Load(), "SPARECAPPCT25": l522SpareCapPct.Load() == 25,
		"UPGFAST": l523UpgFast.Load(), "H8MS8": hedge8Wait == 8*time.Millisecond,
		"RSMAX30000": retireSafeMax == 30*time.Second, "RSTFLUSH": l528RstFlush.Load(),
		"L525TRACE": l525On, "L532TTFB": l532On, "AVOIDSET": l536AvoidSet.Load(), "LITEFAST": l526LiteFast, "SLOWH8": l529SlowH8, "SLOWH8MS2": l529SlowH8Ms == 2*time.Millisecond,
		"SKIPFAST": l539SkipFast.Load(), "SESSWAKE": smux.SessWake(), "SENDBATCH": smuxSendBatch == sendBatchDefault,
		"L540DUPPRIM": l540DupPrim.Load(),
		"L537LASTSUB": l537LastSub.Load(), "L537IDLEHOLD": l537IdleHold.Load(), "L540LASTOPEN": l540LastOpen.Load(), "L549LIVEOPEN": l549LiveOpen.Load(), "L550HSPOOL": l550HSPool.Load(),
		"L543HEAVYKEEP": l543On.Load(), "L553KEEPADAPT": l553Adapt.Load(), "L554MOVEQ": l554MoveQ.Load(), "L546DUPRATE": l546DupRate.Load(),
		"L557DIVSKIP": l557DivSkip.Load(), "L552SRCSPREAD16": exitSpreadN == 16, "L560IDLEKEEP": l560On.Load(),
		"L568CUTLOOP": l568On.Load(), "L562RAWUP": l562RawUp.Load(), "L577TOMBRECHECK": l577On.Load(),
		"L573NEWRESCUE": l573On.Load(), "L578SWITCHALL": l578SwitchAll.Load(), "L580CALLSOON": l580On.Load(),
		"L574CALLFREEZE": l574On.Load(), "L576OPENMOVE": l576On.Load(), "L578UPGRESCUE": l578On.Load(), "L579LIVEDIV": l579On.Load(),
		"L585RRGAP": l585RRGap.Load(), "L587IDLECLOSE": l587On.Load(),
		"L592GOSIGNAL": l592GoSignal, "L592CUTCHECK": l592CutCheck, "L592SURPLUS": l592Surplus,
		"L584CLOSEHOLE": l584On.Load(), "L583CALLQUIET": l583On.Load(), "L589CALLHEARD": l589On.Load(),
		"L590JOINWAIT": l590Join.Load(), "L590ONEIP": l590OneIP.Load() != 0,
		"L591STALLFAST": l591On.Load(), "L591NEVERREAD": l591Never.Load(),
		"L595UPKEEP": l595On.Load(), "L596IDLEDARK": l596On.Load(), "L599JOINWATCH": l599On.Load(),
		"L598SECONDSW": l598On.Load(),
		"L597LINKDEAD": l597Dead.Load(), "L597LONEDARK": l597Lone.Load(), "L597SESSERR": smux.SessEndErr.Load(), "L597HCWAIT": l597Hc.Load(),
		"L606LATESUB": l606Late.Load(), "L606HEDGEFIN": l606HedgeFin.Load(),
		"L607LEND": smux.LendMax.Load() > 0, "L609SLOWWIN": smux.SlowWin.Load(), "L609UPDKEEP": smux.UpdKeep.Load(), "L604DLKEEP": l604On.Load(),
		"L608FRESHTO": l608FreshTo.Load(), "L608HCRESCUE": l608HcRescue.Load(), "L612CALLDARK": l612On.Load() && l612After == 350*time.Millisecond && l612Rate == 500,
		"L613KEEPACK": l613KeepAck.Load(), "L613WRPEND": l613WrPend.Load(), "L613THIRD": l613Third.Load(), "L613HCWATCH": l613HcWatch.Load(), "L613DBG": l613Dbg,
	}
}

// TestRC15p1Defaults: with no HS2_L47x/L48x key set, the rc15.1 release
// defaults hold (HS2_L480 family and HS2_L485_CALLOPEN on, CALLPEND/CALLLIVE
// and l476 off; rc15.3: HS2_L488_FRESHBACK on; rc15p4: HS2_L491_KEEP,
// HS2_L491_HEDGE and HS2_L495_B274LOOP on, HS2_L491_CALL and HS2_L495_ACKSKIP off), including HS2_L480 turning on FASTOPEN/TAILRES whose own
// init (earlier files) stores off. rc15p5: HS2_L495_ACKSKIP, HS2_L496_UPDCALL
// (250 ms), HS2_L499_WAITMS (1000), HS2_L499_FIRSTRESCUE, HS2_L498_DARKLIVE +
// HS2_L500_PINGSIL (a pair) and HS2_L493_SAFEMOVE on; HS2_L497_FRESHPICK and
// the other l493 keys (DUPHOLD, JOINFRESH, JOINTGT, SLOWPRI, RXSTALL, XS,
// XS_DARK, HARD_MS) off; HS2_L502_TOMB on (exit), HS2_L502_TOMBCOUNT off. rc15p6 (l504): HS2_L502_EARLY,
// HS2_L502_REPLAY and HS2_L501_FIRSTBYTE on with HS2_L501_MS=400, HS2_L501_WIN_MS=800.
// rc15p7: HS2_L507_HEDGE on, HS2_L509_CUTIDLE_S=30, HS2_L511_IDLEMOVE on with
// HS2_L511_PER_SEC=500; HS2_L505_JRNARROW stays off (HS2_L508_V6SHARE: cmd/hs2
// TestRC15p7V6ShareDefault). rc15p8: HS2_L512_SAMEPATH on (FRESH_MS 300) and
// HS2_L513_UPGDIAG on; HS2_L512_ALLDARK and HS2_L512_LIVEOPEN stay off;
// HS2_L508_RETIRESAFE on (both ends, HS2_L508_RETIRESAFE_MS 3000);
// HS2_L508_HEDGEFAST on (Iran) and HS2_L514_H8ADAPT on (exit, MAX_MS 40).
// p8c: HS2_L517_CALLDIV on (Iran). p9pre: HS2_L522_SPARECAP off (exit,
// PCT 0) and HS2_L523_UPGFAST off (Iran) (HS2_L523_V6LOG: cmd/hs2
// TestP9preV6LogDefault). rc15p9: HS2_L508_RETIRESAFE_MAX_MS=30000 (l530),
// HS2_L528_RSTFLUSH on (exit, l528), HS2_LITE_HEDGE8_MS=8 (exit, l529),
// HS2_L525_TRACE off (lab only), HS2_L526_LITEFAST off (Iran) and
// HS2_L529_SLOWH8 off (exit, SLOWH8_MS 2). rc15p10 (l534): HS2_L522_SPARECAP
// on with HS2_L522_SPARECAP_PCT=25 (exit); HS2_L532_TTFB on (Iran, log only, l532);
// HS2_L536_AVOIDSET on (both, l536). rc15p11: HS2_L539_SKIPFAST on (Iran, l539),
// HS2_L542_SESSWAKE on (both, l542), HS2_SMUX_SENDBATCH=1 (both, l548);
// HS2_L540_DUPPRIM stays off (l550: F3, the only copy waits on a cut primary).
// rc15p12 (l553/l554/l556): HS2_L543_HEAVYKEEP, HS2_L553_KEEPADAPT and
// HS2_L554_MOVEQ on (sender side); HS2_L546_DUPRATE stays off.
// rc15p13: HS2_L546_DUPRATE on (sender side, rc15p12 8 pairs), HS2_L557_DIVSKIP
// on (Iran, l557) and HS2_L552_SRCSPREAD=16 (exit, l552); HS2_L557_DUPIDX
// and HS2_L555_CAPDEFER are not in this release.
// rc15p15: HS2_L560_IDLEKEEP on (Iran, l560).
// rc15p16: HS2_L568_CUTLOOP on (Iran, l568).
// rc15p17: HS2_L562_RAWUP on (both sides, l562/l569).
// rc15p18: HS2_L577_TOMBRECHECK on (exit, l577), HS2_L573_NEWRESCUE and
// HS2_L580_CALLSOON and HS2_L585_RRGAP on (Iran), HS2_L578_SWITCHALL on (both sides);
// HS2_L574_CALLFREEZE, HS2_L576_OPENMOVE, HS2_L578_UPGRESCUE and
// HS2_L579_LIVEDIV stay off. rc15p19: HS2_L584_CLOSEHOLE and
// HS2_L587_IDLECLOSE on (both sides); HS2_L583_CALLQUIET and HS2_L589_CALLHEARD stay off.
// HS2_L590_ONEIP and HS2_L590_JOINWAIT on (Iran).
// HS2_L591_STALLFAST and HS2_L591_NEVERREAD on (Iran, l591).
// l599, after rc15p19: HS2_L595_UPKEEP on (Iran), HS2_L596_IDLEDARK and
// HS2_L599_JOINWATCH on (both sides). rc15p21: HS2_L597_LINKDEAD and
// HS2_L597_SESSERR on (both sides), HS2_L597_LONEDARK on (Iran).
// l608: HS2_L608_HCRESCUE on (both sides), HS2_L608_FRESHTO stays off.
// l612: HS2_L612_CALLDARK on (both sides), HS2_L612_MS=350, HS2_L612_PER_SEC=500.
// l613: HS2_L613_KEEPACK, HS2_L613_WRPEND and HS2_L613_THIRD are on (both sides), HS2_L613_HCWATCH stays off.
func TestRC15p1Defaults(t *testing.T) {
	for _, k := range []string{"HS2_L480", "HS2_L480_STICK", "HS2_L480_LIVEPICK", "HS2_L480_NEWPICK",
		"HS2_L478_FASTOPEN", "HS2_L477_TAILRES", "HS2_L480D_PAIRSK", "HS2_L480D_CALLPEND",
		"HS2_L480D_CALLLIVE", "HS2_L485_CALLOPEN", "HS2_L488_FRESHBACK", "HS2_L476_JOINRES", "HS2_L476_JOINPRIM",
		"HS2_L491", "HS2_L491_KEEP", "HS2_L491_HEDGE", "HS2_L491_CALL", "HS2_L495_B274LOOP", "HS2_L495_ACKSKIP",
		"HS2_L496_UPDCALL", "HS2_L496_UPDTIME", "HS2_L499_WAITMS", "HS2_L499_FIRSTRESCUE", "HS2_L498_DARKLIVE",
		"HS2_L500_PINGSIL", "HS2_L493_SAFEMOVE", "HS2_L497_FRESHPICK", "HS2_L493_DUPHOLD", "HS2_L493_JOINFRESH",
		"HS2_L493_JOINTGT", "HS2_L493_SLOWPRI", "HS2_L493_RXSTALL", "HS2_L493_XS", "HS2_L493_XS_DARK", "HS2_L493_HARD_MS",
		"HS2_L502_TOMB", "HS2_L502_TOMBCOUNT", "HS2_L502_EARLY", "HS2_L502_REPLAY", "HS2_L501_FIRSTBYTE", "HS2_L501_MS", "HS2_L501_WIN_MS",
		"HS2_L507_HEDGE", "HS2_L509_CUTIDLE_S", "HS2_L511_IDLEMOVE", "HS2_L511_PER_SEC", "HS2_L505_JRNARROW",
		"HS2_L512_SAMEPATH", "HS2_L512_FRESH_MS", "HS2_L512_ALLDARK", "HS2_L512_LIVEOPEN", "HS2_L513_UPGDIAG",
		"HS2_L508_RETIRESAFE", "HS2_L508_RETIRESAFE_MS", "HS2_L508_HEDGEFAST", "HS2_L514_H8ADAPT", "HS2_L514_H8ADAPT_MAX_MS", "HS2_L517_CALLDIV",
		"HS2_L522_SPARECAP", "HS2_L522_SPARECAP_PCT", "HS2_L523_UPGFAST", "HS2_LITE_HEDGE8_MS", "HS2_L508_RETIRESAFE_MAX_MS",
		"HS2_L528_RSTFLUSH", "HS2_L525_TRACE", "HS2_L526_LITEFAST", "HS2_L529_SLOWH8", "HS2_L529_SLOWH8_MS", "HS2_L532_TTFB", "HS2_L536_AVOIDSET",
		"HS2_L539_SKIPFAST", "HS2_L542_SESSWAKE", "HS2_SMUX_SENDBATCH", "HS2_L540_DUPPRIM",
		"HS2_L537_LASTSUB", "HS2_L537_IDLEHOLD", "HS2_L540_LASTOPEN", "HS2_L549_LIVEOPEN", "HS2_L550_HSPOOL",
		"HS2_L543_HEAVYKEEP", "HS2_L553_KEEPADAPT", "HS2_L554_MOVEQ", "HS2_L546_DUPRATE",
		"HS2_L557_DIVSKIP", "HS2_L552_SRCSPREAD", "HS2_L560_IDLEKEEP",
		"HS2_L568_CUTLOOP", "HS2_L562_RAWUP", "HS2_L577_TOMBRECHECK",
		"HS2_L573_NEWRESCUE", "HS2_L578_SWITCHALL", "HS2_L580_CALLSOON",
		"HS2_L574_CALLFREEZE", "HS2_L576_OPENMOVE", "HS2_L578_UPGRESCUE", "HS2_L579_LIVEDIV", "HS2_L585_RRGAP", "HS2_L587_IDLECLOSE",
		"HS2_L584_CLOSEHOLE", "HS2_L583_CALLQUIET", "HS2_L589_CALLHEARD",
		"HS2_L592_GOSIGNAL", "HS2_L592_CUTCHECK", "HS2_L592_SURPLUS", "HS2_L590_JOINWAIT", "HS2_L590_ONEIP",
		"HS2_L591_STALLFAST", "HS2_L591_NEVERREAD",
		"HS2_L595_UPKEEP", "HS2_L596_IDLEDARK", "HS2_L599_JOINWATCH", "HS2_L598_SECONDSW",
		"HS2_L597_LINKDEAD", "HS2_L597_LONEDARK", "HS2_L597_SESSERR", "HS2_L597_HOLD_S", "HS2_L597_HCWAIT",
		"HS2_L606_LATESUB", "HS2_L606_HEDGEFIN", "HS2_L608_FRESHTO", "HS2_L608_HCRESCUE", "HS2_L612_CALLDARK", "HS2_L612_MS", "HS2_L612_PER_SEC",
		"HS2_L613_KEEPACK", "HS2_L613_WRPEND", "HS2_L613_THIRD", "HS2_L613_HCWATCH", "HS2_L613_DBG",
		"HS2_L607_LEND", "HS2_L607_LEND_MB", "HS2_L609_SLOWWIN", "HS2_L609_UPDKEEP", "HS2_L604_DLKEEP"} {
		if _, ok := os.LookupEnv(k); ok {
			t.Skipf("%s set in the environment", k)
		}
	}
	want := map[string]bool{"STICK": true, "LIVEPICK": true, "NEWPICK": true, "FASTOPEN": true,
		"TAILRES": true, "PAIRSK": true, "CALLOPEN": true, "FRESHBACK": true,
		"L491KEEP": true, "L491HEDGE": true, "L491CALL": false, "B274LOOP": true, "ACKSKIP": true,
		"UPDCALL": true, "WAITMS1000": true, "FIRSTRESCUE": true, "DARKLIVE": true, "PINGSIL": true, "SAFEMOVE": true,
		"FRESHPICK": false, "DUPHOLD": false, "JOINFRESH": false, "JOINTGT": false, "SLOWPRI": false, "RXSTALL": false,
		"XS": false, "XSDARK": false, "HARD": false, "TOMB": true, "TOMBCOUNT": false, "EARLY": true, "REPLAY": true, "FIRSTBYTE": true, "L501MS400": true, "L501WIN800": true,
		"L507HEDGE": true, "CUTIDLE30": true, "IDLEMOVE": true, "L511PS500": true, "JRNARROW": false,
		"SAMEPATH": true, "L512FRESH300": true, "ALLDARK": false, "LIVEOPEN": false, "UPGDIAG": true,
		"RETIRESAFE": true, "RSQUIET3000": true, "HEDGEFAST": true, "H8ADAPT": true, "H8AMAX40": true, "CALLDIV": true,
		"SPARECAP": true, "SPARECAPPCT25": true, "UPGFAST": false, "H8MS8": true, "RSMAX30000": true,
		"RSTFLUSH": true, "L525TRACE": false, "L532TTFB": true, "AVOIDSET": true, "LITEFAST": true, "SLOWH8": true, "SLOWH8MS2": true,
		"CALLPEND": false, "CALLLIVE": false, "JOINRES": false, "JOINPRIM": false,
		"SKIPFAST": true, "SESSWAKE": true, "SENDBATCH": true, "L540DUPPRIM": false,
		"L537LASTSUB": true, "L537IDLEHOLD": true, "L540LASTOPEN": true, "L549LIVEOPEN": true, "L550HSPOOL": true,
		"L543HEAVYKEEP": true, "L553KEEPADAPT": true, "L554MOVEQ": true, "L546DUPRATE": true,
		"L557DIVSKIP": true, "L552SRCSPREAD16": true, "L560IDLEKEEP": true, "L568CUTLOOP": true, "L562RAWUP": true, "L577TOMBRECHECK": true,
		"L573NEWRESCUE": true, "L578SWITCHALL": true, "L580CALLSOON": true, "L585RRGAP": true,
		"L574CALLFREEZE": false, "L576OPENMOVE": false, "L578UPGRESCUE": false, "L579LIVEDIV": false, "L587IDLECLOSE": true,
		"L584CLOSEHOLE": true, "L583CALLQUIET": false, "L589CALLHEARD": false,
		"L592GOSIGNAL": true, "L592CUTCHECK": true, "L592SURPLUS": true, "L590JOINWAIT": true, "L590ONEIP": true,
		"L591STALLFAST": true, "L591NEVERREAD": true,
		"L595UPKEEP": true, "L596IDLEDARK": true, "L599JOINWATCH": true, "L598SECONDSW": true,
		"L597LINKDEAD": true, "L597LONEDARK": true, "L597SESSERR": true, "L597HCWAIT": true,
		"L606LATESUB": true, "L606HEDGEFIN": true, "L608FRESHTO": false, "L608HCRESCUE": true, "L612CALLDARK": true,
		"L613KEEPACK": true, "L613WRPEND": true, "L613THIRD": true, "L613HCWATCH": false, "L613DBG": false,
		"L607LEND": true, "L609SLOWWIN": true, "L609UPDKEEP": true, "L604DLKEEP": false}
	for k, w := range want {
		if rc15p1Snap[k] != w {
			t.Errorf("%s default = %v, want %v", k, rc15p1Snap[k], w)
		}
	}
}
