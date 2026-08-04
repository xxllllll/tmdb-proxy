// 结构化日志输出。时间戳使用本地时区(尊重 TZ 环境变量)。

function localIso(date = new Date()) {
	const off = -date.getTimezoneOffset(); // 东八区 => +480 分钟
	const sign = off >= 0 ? "+" : "-";
	const abs = Math.abs(off);
	const hh = String(Math.floor(abs / 60)).padStart(2, "0");
	const mm = String(abs % 60).padStart(2, "0");
	// 先把 UTC 墙钟时间平移到本地墙钟，再拼接本地 offset
	const localWall = new Date(date.getTime() + off * 60000)
		.toISOString()
		.replace(/Z$/, "");
	return localWall + sign + hh + ":" + mm;
}

function logLine(level, event, fields) {
	const payload = {
		time: localIso(),
		level,
		event,
		...fields,
	};
	const writer = level === "error" ? console.error : console.log;
	writer(JSON.stringify(payload));
}

module.exports = { localIso, logLine };
