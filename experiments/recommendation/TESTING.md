# 离线推荐实验

从仓库根目录运行 `python3 -B -m unittest discover -s experiments/recommendation`。常规测试使用构造数据，无需启动服务。

真实项目的讨论片段、标注、回放报告和特征留在本地。未提供这些文件时，测试会跳过 8 项依赖历史快照的检查。完整复核需要同一批次的 intent、reports、policies 目录和 oracle_cases.json。不要将原始会话、问题或模型输出提交到公开仓库。
