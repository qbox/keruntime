# streamd 动态主池影子发布器

关联 [keruntime #53](https://github.com/qbox/keruntime/issues/53)。本目录可在 Python 3.12 下独立运行。所有写入只针对本地演练数据库和配置过的影子报告服务。没有 kubeconfig、Pod 删除、实际调度开关、准入注册或生产放量入口。演练事件不能导入生产任务队列。

## 本地验证

从 keruntime 根目录运行。Q 指向相邻直播 QoS 服务的工作树。前两条演练用标准库即可，HTTP 联调另需 Flask。演练使用虚拟时钟和合成流量，不访问线上，不上传报告。

```sh
Q=../../live_base/flask_realtime_live_streaming_qos_report
D="$(mktemp -d)"
python3 -m unittest discover -s hack/streamd_rollout
python3 hack/streamd_rollout/rehearse.py "$Q" "$D/success" --size 1430
python3 hack/streamd_rollout/rehearse.py "$Q" "$D/stop" --size 1430 --fault 3
python3 hack/streamd_rollout/rehearse.py "$Q" "$D/reject" --size 1430 --fault 6
PYTHONPATH="$Q" python3 hack/streamd_rollout/rehearse_http.py
```

每次使用空目录。成功时生成 R1 至 R6 的 HTML、gateway.db、reports.db。故障组将一个节点的播放 5xx 提高至 8%。R3 只允许前 25 台，R6 失败保留已替换记录但不完成验收。HTTP 脚本在本机随机端口验证完整请求、回读和核验。

## 影子接入

1. 按直播 QoS 仓库的 STREAMD.md 启用独立服务。客户端设置 STREAMD_SHADOW_URL 为服务根 URL，STREAMD_SHADOW_TOKEN 为专用凭据。使用受限目录，一套集群、命名空间和 DaemonSet 共用一个本地 SQLite 文件。适用于单写入端。禁止复制数据库给另一台并行执行。
2. 从生产使用的 /root 模板与在线对象核对 OnDelete、UID、代次、终止行为。忽略 /opt 旧模板。预先按地域、运营商、源版本、协议和流量档选择顺序。确认独立 canary、静态池和已有目标版本的暴露量。计划中 nodes 是固定的嵌套顺序，group 是同类对照与容量约束的分层标识。excluded 只填写已知原版本的保留节点。身份不清的节点拒绝模拟准入。
3. 通过 `python3 shadow.py DB ACTION` 从标准输入传入 JSON。init 接收完整计划。lease 接收 holder 并返回 epoch。除 init、status、pause、lease 外每次提交都带 holder 和 epoch。每个执行实例使用唯一 holder。租约 60 秒，至少每 15 秒续租一次。接管后先对账再恢复。
4. 按 drain、replace、reconcile 记录观察到的单机过程。rehearse.py 中的 replace 展示字段。budget 中 global 与 zones 已扣除自然故障，网关另扣除排流中、待恢复及在途节点，上限 5。摘流不等于允许换版。只有近 15 秒内的调度摘流证明、零存量连接、边缘在线、容量、节点与 Pod 身份、代次全部符合才受理替换。超过 300 秒仍未排空时提交失败证据并恢复原调度。实际进程退出、新 Pod、运行摘要、探测、调度恢复和真实流量证据缺一不可。
5. 阶段成员全部完成后调用 stabilize 并传入 snapshot_path，记录每个节点的 Pod UID 和容器重启计数。再运行 `python3 watch.py DB SNAPSHOT HOLDER EPOCH`。监控器每 10 秒读取原子替换的 JSON 快照，命令只跟踪当前阶段。快照结构见 rehearse_http.py，来自只读 Node、Pod、DaemonSet、Runtime 和独立业务证据。images 需要经镜像清单核实的 imageID 到完整摘要映射。since 与 until 必须来自连续观测记录，不能由单次 Ready 推断。快照超过 30 秒、外部告警、Pod UID 或重启计数变化时暂停。通过后仅解锁下一阶段的演练操作。
6. status 查看进度。pause 传 reason。未受理节点进入 RESTORE，已受理节点进入 INFLIGHT 等待对账。
   - report 传 snapshot_path，指向 watch 使用的刷新快照文件。可附带同样包含 at 和 inventory 的 snapshot 作为初次观测。报告提交与回读后，放行前会重新读取文件。故障报告可传 incident 和空 observed。
   - 响应丢失时用 retry 取回原请求。仍在 EVALUATE 时传 snapshot_path 供放行前核验。PAUSED 状态的重试仅记录报告结果。
   - OLD 或 NEW 节点自然重建后，暂停并用 reconcile 核对新 Pod UID、原 Pod UID（old_pod）、DaemonSet UID、代次、旧进程退出及接流证据。对账保留节点镜像摘要，恢复时重新稳定并观察。
   - resume 指定 reason。迟到数据用 same_window 保留原窗口及 offset，其他情况重新 stabilize。复检报告附带原因。如果新窗口还未完成就再次故障，记录事故事件并保留原报告修订。恢复时仅撤销可以按窗口规则确定会被拒绝的待决故障报告，响应丢失仍用 retry 对账。
   - rollback 说明授权原因。节点对账完成后，启动回滚时会在同一事务中撤销待决评估。逐台传 rollback=true 走排流和替换流程，最后用 finish_rollback 核对所有原摘要。
7. identity.admission 供本地模拟主池 Pod CREATE 镜像选择和最终验证。按 DaemonSet UID、节点名和实时 Node UID 读取版本，兼容 nodeAffinity。控制服务不可达、未知用户态映射或新节点一律拒绝。这一取舍意味着故障时可能无法重建。R6 后继续保留例外版本，不能通过删除记录解除限制。

## 尚未接入生产的依赖

- 真实摘流、长连接计数、进程退出、业务接流、独立心跳和容量证明的采集适配器。现有文件接收调用方提供的证据，无法证明来源。
- 生产写入受理端的强制代次检查、UID 条件删除与真实 API 响应丢失对账。SQLite 只保证本地受理顺序，无法约束绕过该网关的外部操作。
- 准入策略的实际部署、高可用和已升级、旧版、例外节点的故障重建验证。R6 维护模板及补升需另行验证。
- 同版本多时段回放、业务阈值签收、隔离 KE 长连接和边云断连演练。当前结果不可作为生产放行依据。

本地 mikud-live 的 netprobe-srv 源码里，PostNodesOffline 会删除 DNS 记录、将节点设为 NODE_DISABLED 并更新持久化记录。DisableNode 还会从检查集合移除节点。该路径不提供存量连接已排空的证明，演练工具没有调用该接口。
