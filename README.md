# fib-scanner-lite

Liu 的 Fib 框架扫描器 Go 精简版：单二进制、零依赖，目标极低配置
VPS（256MB 内存）也能跑。原版 Python 见
[ee52971537-sketch/fib-scanner](https://github.com/ee52971537-sketch/fib-scanner)。

## 保留的核心

- 双数据源：Binance USDT 永续（默认）/ OKX USDT 永续（`DATASOURCE=okx-swap`
  或 `-datasource okx-swap`），6 币种：BTC / ETH / NVDA / SOL / XAU / TSLA。
  Binance 被地域封的机器（如 EUserv 德国 IP）用 OKX，OKX 被封的用 Binance
- 11 个周期：5m 15m 30m 45m 1h 2h 3h 4h 1d 1w 1M（45m/3h 由 15m/1h 合成）
- 确认模式（confirmed，与图表同步；实时模式暂停，字段写 null 与原版一致）
- 四点矩形 Fib：摆动状态机 lookback 50，转换才重置 topRun/bottomRun
- 框架选择：78.6% / 61.8% / 50% 最深优先（容差带触碰，end anchor 之后）
- 触碰计数：原始 [low, high] 包含精确框架线的 K 线根数，含形成中那根
- 利润百分比写死：最大 = 框架线 → 23.6%，最小 = 框架线 → 首个反弹目标
  （78.6%→50%、61.8%→38.2%、50%→23.6%）
- 综合判断三行（上升/下降框架计数 + 大周期/小周期趋势）
- 并行拉取全部 K 线（6 币 × 9 原生周期并发）
- 震荡波 / RSI 均线 / 资金流状态行（osc.py 移植，框架卡片上显示；
  1w 在 OKX 上用 UTC 周线缓存 `weekly_cache_okx-swap_<币>.json`，
  与 Python 版同格式，历史回填完整前不显示 1w 状态行）
- 白线·月湾快照（radius_keltner.py 移植，每周期迷你 SVG）
- 内置网站：`-serve` 模式把 `fib.html` 嵌入二进制直接提供，
  扫描循环同进程运行，页面上的数据源切换 / 币种增删 / 模式暂停 /
  刷新按钮全部可用（设置存 `config.json`，改完立即触发一轮扫描）
- 输出 `dashboard_snapshot.json`，字段与原版兼容

## 未移植（精简取舍）

- 实时模式框架（页面下拉选「实时」会显示已暂停，选「确认」即可；
  模式暂停开关对确认模式有效）
- 现货 / 美股 / A股数据源（页面下拉里选了会报错，精简版只有
  Binance/OKX 永续）
- Telegram 提醒

## 实测（2026-12-14，Switched Cloud 法国机，Binance 永续）

| | Go 精简版 | Python 原版 |
|---|---|---|
| 一轮耗时 | **1.4 秒** | 33.6 秒 |
| 峰值内存 | **25.8 MB** | — |
| 二进制 | 5.3 MB 静态单文件 | Python + 3 个 .py |
| 框架结果 | 34 个框架，66/66 周期与原版 `swing_confirmed` 逐项一致（框架档位、触碰数、框架价、利润%），6 币综合判断全一致 | |

注：Binance 接口有地域限制，部署机器需能直连 fapi.binance.com。

OKX 实测（2026-12-14，Muse VM 直连 OKX）：一轮 61 秒（VM 到 OKX 单请求
约 1 秒延迟 + 110ms 限流间隔，OKX 公开接口限 20 次/2 秒；部署机延迟低
则快得多），6 币 34 个框架，error=None。BTC/ETH 共 22 个周期与 Python 版
同数据对比 21 个逐项精确一致（框架档位、触碰数、框架价、top/bottom、
五档价位），1 个触碰数差 1 为两次运行间隔内形成中 K 线扩张所致。

## 编译

```bash
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o fib-scanner-lite .
# ARM 小鸡：GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o fib-scanner-lite .
```

## 运行

```bash
# 网站模式（推荐）：仪表盘 + 扫描循环一个进程，浏览器开
# http://<机器IP>:8080/fib.html
DATASOURCE=okx-swap ./fib-scanner-lite -serve            # OKX 数据源
./fib-scanner-lite -serve -port 25892                    # 改端口，默认 Binance
./fib-scanner-lite -serve -addr 127.0.0.1 -port 8080     # 只绑本机，配隧道用

./fib-scanner-lite -once            # 跑一轮（配 cron 每 5 分钟，默认 Binance）
DATASOURCE=okx-swap ./fib-scanner-lite -once   # OKX 永续数据源
./fib-scanner-lite -loop            # 常驻扫描（无网站），每 300 秒一轮
./fib-scanner-lite -once -dir /srv/fib   # 快照/配置写到指定目录
```

cron 示例：

```
*/5 * * * * cd /srv/fib && ./fib-scanner-lite -once >> scanner.log 2>&1
```

注意：网站无登录验证，能打开页面的人就能改设置。公网使用请绑
`-addr 127.0.0.1` 再套 Cloudflare Tunnel + Access（同 Solare 做法），
或至少只在内网/隧道里开。数据源、币种、模式暂停存在同目录
`config.json`，重启不丢；`-datasource` / `DATASOURCE` 优先于它。

指标数值验证：`compare_test.go` 用同数据对比 Python 版
osc.py / radius_keltner.py（`BARS_JSON=<文件> go test -run
TestPythonParity -v .`），2026-12-14 实测 BTC/ETH 15m/1h/4h/1d/1M
共 20 组震荡波/RSI/资金流/白线月湾数值逐项精确一致。
