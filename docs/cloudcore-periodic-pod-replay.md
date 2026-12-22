# CloudCore 在线节点的周期补偿

节点持续在线时，重连和 Node Ready 事件可能一直不会再次发生。CloudHub 可以定期
从共享 Pod 缓存挑出仍有异常的 UID，复用现有会话的串行发送队列。默认关闭。
无需改 EdgeCore，也不启动 SyncController 或增加 ObjectSync 集合查询。

## 灰度配置

以下示例展示三个选择器的关系。合并到现有配置时，保留已有的命名空间、
终止补偿选择器和 Pending 选择器。只新增 `periodicPodReplayNodeSelector` 即可
限定新功能的节点范围。开启前确认选中节点上已标记删除的实例可以退出。

```yaml
modules:
  cloudHub:
    enable: true
    objectSyncOnDemand: true
    objectSyncNamespace: default
    periodicPodReplayNodeSelector: "ops.example.com/repair=canary"
    terminatingPodReplayNodeSelector: "ops.example.com/term=yes"
    pendingPodReplayNodeSelector: "ops.example.com/pending=yes"
  edgeController:
    enable: true
  syncController:
    enable: false
  dynamicController:
    enable: false
```

只有持有当前会话的 CloudCore 处理 Ready 的边缘节点。补偿仅覆盖
`objectSyncNamespace`，额外工作负载命名空间不参与。以下时间为最早入队条件，
实际恢复时间还取决于下一轮扫描、队列、网络及边端执行。

| 路径 | 节点范围 | 触发条件 |
|---|---|---|
| 周期就绪补偿 | periodic | Running、未删除、ContainersReady 为 True、所有 readiness gates 满足、Ready 为 False 且最后转换时间已过去至少两分钟。时间缺失时跳过。 |
| 周期终止补偿 | periodic 与 terminating 的交集 | 已超过 deletionTimestamp 一分钟。该时间戳已包含删除宽限期。每次发送前用 API GET 核实相同 UID、节点和删除状态。 |
| 已有 Pending 补偿 | pending | 每 30 秒检查创建已满两分钟、已绑定、无启动报告且无确认检查点的 Pod。详见 [Pending 补偿](cloudcore-pending-replay.md)。 |

周期就绪与终止共用每实例每秒 5 个候选、突发 2 个的入队预算。每轮结束一分钟后
开始下一轮。同一 UID 持续异常时按 1、2、4、8 分钟退避，后续间隔上限为 8 分钟，
在下一轮扫描时判断是否到期。状态恢复后下一轮移除退避记录，转为删除时独立计时。
原有事件补偿仍独立工作。重发完整 Pod 更新，保留正常更新和删除的优先级。
CloudHub 不直接改 Ready，不强删 Pod。已过期的终止请求可能让旧容器立即退出。

## 验收与停止

观察 `KeRuntime_CloudHub_objectsync_delivery_events_total` 的 `result` 标签。
`periodic_readiness_candidate`、`periodic_termination_candidate` 计入队候选，
`pod_readiness_replay_ack`、`pod_termination_replay_ack` 包括事件触发的确认。
ACK 仅表示消息收到。核对同一 UID 的云端 Ready 和边端容器 ID、PID、重启次数，
删除场景还要核对原 UID、边端记录与运行时任务均已消失。检查恢复后候选数停止增长。
离线、真实探针失败、镜像或挂载错误、finalizer 阻塞需另行处理。

移除节点上的 canary 标签即可停止该节点后续周期补偿。已经发送的终止更新无法撤销。
永久关闭可移除新配置字段并按原发布方式滚动生效，保留其他补偿设置。
