# 安装与设置指南 (Setup Guide)

本文档介绍如何快速安装和配置 PicoClaw。

## 快速开始

1. 克隆仓库：
   ```bash
   git clone https://github.com/sipeed/picoclaw.git
   cd picoclaw
   ```
2. 编译或运行：
   ```bash
   go build -o picoclaw ./cmd/picoclaw
   ```
3. 初始化配置：
   ```bash
   ./picoclaw onboard
   ```