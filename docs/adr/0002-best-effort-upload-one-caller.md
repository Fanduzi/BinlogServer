# 尽力上传只留一个调用方

首次上传在执行器、重试在调度器，各有一份 FileUploader，object key 只在一处算、另一处盲信。决定：封文件留在执行器；上传（首次和重试）收成一处。不重开 `docs/develop/plans/2026-03-28-multicloud-storage-adr.md`：各云仍各用官方 SDK，共用 FileUploader。加深的是调用它的那一处，不是再做一层云 SDK。

## 有目录的 run 不等待首次上传

轮转已经先封存旧文件、写下一文件 checkpoint 并打开下一文件，但同步等待 put 仍占住消费事件的那条链。上传限速时，下一条事件不能被 Runner 取出，后续 fsync 和 checkpoint 一起停顿。修复不能靠缩短上传超时或改延迟门槛。

使用默认 `WithUploader` 且配置了文件 metadata writer 的 run，在文件及 `SEALED / UPLOAD_FAILED`（`upload pending`）目录行写成后，交给本 run 持有的首次上传通道。每个 run 只有一个上传协程、一个等待项；满了不等待，保留目录行和本地文件，由已有后台补传读取。内存不按封存段数量增长。首次和补传继续共用 `ApplySealedUpload`，不另造上传、摘要或校验策略。

上传协程继承 run 的 fencing identity，每次实际上传仍通过原有失租检查和上传超时。put 失败仍是 best-effort；写上传结果失败、失租等原本会返回的错误不能被后台化吞掉，必须取消本 run 并将原错误交回调度器。退出时先取消上传上下文，再等待所属协程结束；未开始或未成功记成已上传的段保持 pending，不能凭 run 退出便算远端备份完整。`fsync -> checkpoint` 的顺序不变。

没有文件 metadata writer 的旧模式不能依赖此通道满时的持久补偿，继续使用原同步路径；自定义 `WithSealedHandler` 的回调契约也不变。本次修复和 H1 短门禁只验证有 metadata 目录的默认上传路径，不把无目录模式提升成已验证的上传隔离能力。
