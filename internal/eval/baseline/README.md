# eval 基线

每个 `provider-model.json` 记录一次「模型 + commit」下的逐任务通过率，用于下一次运行判定回归。

- 写基线：`tigerAgent/scripts/eval.sh --write-baseline`（或 `tigerAgent eval` 带同参数）。
- 换模型、换 provider 后必须重建基线，否则报告会标 `基线：已失效` 并跳过回归判定（旧分数与新配置不可比）。
- 基线文件入库，随 PR 一起 review：「这个改动让哪条基线掉分」是改动的必答项。

规则与判定阈值见 [doc/tigerAgent-eval-harness-plan.md](../../../doc/tigerAgent-eval-harness-plan.md)。
