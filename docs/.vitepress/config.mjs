import { readFileSync, writeFileSync } from 'node:fs'
import { join } from 'node:path'
import { defineConfig } from 'vitepress'
import { withMermaid } from 'vitepress-plugin-mermaid'
import llmstxt from 'vitepress-plugin-llms'
import {
  crawlerHeadTags,
  regroupLlmsTxtByLanguage,
  reorderLlmsFullByLanguage,
  shouldDropFromSitemap,
  SITE_ORIGIN
} from './seo.mjs'

export default withMermaid(defineConfig({
  title: "CubeSandbox",
  description: "Instant, Concurrent, Secure & Lightweight Sandbox Service for AI Agents",
  srcExclude: ['**/_template.md'],
  cleanUrls: true,

  sitemap: {
    hostname: SITE_ORIGIN,
    transformItems(items) {
      return items.filter((item) => !shouldDropFromSitemap(item.url))
    }
  },

  vite: {
    plugins: [
      ...llmstxt({
        domain: SITE_ORIGIN,
        title: 'CubeSandbox',
        generateLLMsTxt: true,
        generateLLMsFullTxt: true,
        generateLLMFriendlyDocsForEachPage: true,
        stripHTML: true,
        injectLLMHint: false,
        excludeUnnecessaryFiles: false,
        excludeIndexPage: false,
        excludeBlog: false,
        ignoreFiles: [
          '**/_template.md',
          'github.md'
        ]
      })
    ]
  },

  transformHead({ pageData }) {
    return crawlerHeadTags({ relativePath: pageData.relativePath })
  },

  buildEnd(siteConfig) {
    const llmsTxt = join(siteConfig.outDir, 'llms.txt')
    writeFileSync(llmsTxt, regroupLlmsTxtByLanguage(readFileSync(llmsTxt, 'utf8')))
    const llmsFull = join(siteConfig.outDir, 'llms-full.txt')
    writeFileSync(llmsFull, reorderLlmsFullByLanguage(readFileSync(llmsFull, 'utf8')))
  },

  markdown: {
    // Shiki has no bundled PromQL grammar; alias so ```promql blocks do not warn.
    languageAlias: {
      promql: 'js'
    }
  },
  
  head: [
    ['link', { rel: 'icon', type: 'image/svg+xml', href: '/favicon.svg' }]
  ],
  
  themeConfig: {
    outline: { level: [1, 3] },
    logo: '/logo.svg',
    socialLinks: [
      { icon: 'github', link: 'https://github.com/tencentcloud/CubeSandbox' }
    ],
    search: {
      provider: 'local',
      options: {
        miniSearch: {
          options: {
            tokenize: (text) => text
              ? text.split(/([\u4e00-\u9fa5])|[\s\W]+/).filter(Boolean)
              : []
          },
          searchOptions: {
            fuzzy: 0.2,
            prefix: true,
            boost: { title: 4, text: 2, titles: 1 }
          }
        },
        _render(src, env, md) {
          const html = md.render(src, env)
          if (env.frontmatter?.search === false) return ''
          const fm = env.frontmatter ?? {}
          if (!html.trim()) {
            // No markdown body (e.g. external-link blog posts).
            // Build a synthetic VitePress-style heading so splitPageIntoSections
            // picks it up. The actual page will redirect to externalUrl on load.
            if (!fm.title) return ''
            const slug = fm.title.toLowerCase()
              .replace(/\s+/g, '-')
              .replace(/[^\w-]/g, '')
              .replace(/-+/g, '-')
            return `<h1 id="${slug}" tabindex="-1">${fm.title} <a class="header-anchor" href="#${slug}">\u200B</a></h1>${fm.description ? `<p>${fm.description}</p>` : ''}`
          }
          // Inject frontmatter description right after the first heading so it
          // becomes part of that section's indexed text.
          if (fm.description) {
            return html.replace(/(<\/h[1-6]>)/, `$1<p>${fm.description}</p>`)
          }
          return html
        },
        locales: {
          root: {
            translations: {
              button: { buttonText: 'Search', buttonAriaLabel: 'Search docs' },
              modal: {
                displayDetails: 'Display detailed list',
                resetButtonTitle: 'Reset search',
                backButtonTitle: 'Close search',
                noResultsText: 'No results for',
                footer: {
                  selectText: 'to select',
                  navigateText: 'to navigate',
                  closeText: 'to close'
                }
              }
            }
          },
          zh: {
            translations: {
              button: { buttonText: '搜索', buttonAriaLabel: '搜索文档' },
              modal: {
                displayDetails: '显示详细列表',
                resetButtonTitle: '清空搜索',
                backButtonTitle: '关闭搜索',
                noResultsText: '没有找到相关结果',
                footer: { selectText: '选择', navigateText: '切换', closeText: '关闭' }
              }
            }
          }
        }
      }
    }
  },

  locales: {
    root: {
      label: 'English',
      lang: 'en',
      themeConfig: {
        nav: [
          { text: 'Home', link: '/' },
          { text: 'Guide', link: '/guide/introduction' },
          { text: 'Architecture', link: '/architecture/overview' },
          {
            text: 'Community',
            items: [
              { text: 'Developer', link: '/dev/' },
              { text: 'Cube 100 Program', link: '/guide/cube100' },
              { text: 'Contributing', link: 'https://github.com/tencentcloud/CubeSandbox/blob/master/CONTRIBUTING.md' }
            ]
          },
          { text: 'Blog', link: '/blog/' },
          { text: 'Changelog', link: '/changelog/' },
          { text: 'QualityStatus', link: '/guide/quality-status' },
          { text: 'Contributors', link: '/contributors' },
          { text: 'About us', link: '/about-us' }
        ],
        sidebar: {
          '/blog/': [],
          '/guide/': [
            {
              text: 'Getting Started',
              items: [
                { text: 'Introduction', link: '/guide/introduction' },
                { text: 'Quick Start', link: '/guide/quickstart' },
                { text: 'Sandbox Basics', link: '/guide/getting-started' },
                { text: 'E2B Compatibility', link: '/guide/e2b-compatibility' }
              ]
            },
            {
              text: 'Deployment',
              items: [
                { text: 'PVM Deployment', link: '/guide/pvm-deploy' },
                { text: 'Bare-Metal Deployment', link: '/guide/bare-metal-deploy' },
                { text: 'Self-Build Deployment', link: '/guide/self-build-deploy' },
                { text: 'Multi-Node Cluster', link: '/guide/multi-node-deploy' },
                { text: 'Production Deployment Selection', link: '/guide/deployment-selection' },
                {
                  text: 'Kubernetes Deployment',
                  link: '/guide/kubernetes/',
                  collapsed: true,
                  items: [
                    { text: 'Overview', link: '/guide/kubernetes/' },
                    { text: 'Helm Install', link: '/guide/kubernetes/install' },
                    { text: 'Architecture', link: '/guide/kubernetes/architecture' },
                    { text: 'Upgrade', link: '/guide/kubernetes/upgrade' },
                    { text: 'FAQ', link: '/guide/kubernetes/faq' }
                  ]
                },
                { text: 'Hybrid Deployment', link: '/guide/hybrid-deploy' },
                { text: 'Offline Deployment', link: '/guide/offline-deploy' },
                { text: 'Development Environment (QEMU VM)', link: '/guide/dev-environment' },
                { text: 'Downloads & Releases', link: '/guide/downloads' }
              ]
            },
            {
              text: 'Tutorials',
              items: [
                { text: 'Example Projects', link: '/guide/tutorials/examples' },
                {
                  text: 'SDK',
                  collapsed: true,
                  items: [
                    { text: 'Python', link: '/guide/tutorials/sdk/python' },
                    { text: 'Go', link: '/guide/tutorials/sdk/go' },
                    { text: 'Node.js', link: '/guide/tutorials/sdk/nodejs' }
                  ]
                }
              ]
            },
            {
              text: 'Sandbox',
              items: [
                { text: 'Sandbox Lifecycle', link: '/guide/lifecycle' },
                { text: 'Lifecycle Webhooks', link: '/guide/webhooks' },
                { text: 'Sandbox QoS', link: '/guide/qos' },
                { text: 'Sandbox Memory Optimization & Reclaim', link: '/guide/memory-reclaim' },
                { text: 'Snapshot, Rollback & Clone', link: '/guide/snapshot-rollback-clone' },
                {
                  text: 'Cross-Node Migration',
                  collapsed: true,
                  items: [
                    { text: 'Migration Overview', link: '/guide/cross-node-snapshot/requirements' },
                    { text: 'Cubestor Service', link: '/guide/cross-node-snapshot/cubestor' },
                    { text: 'Cubestor Shared Backend Plugins', link: '/guide/cross-node-snapshot/cubestor-plugins' },
                    { text: 'JuiceFS Service', link: '/guide/cross-node-snapshot/juicefs' }
                  ]
                }
              ]
            },
            {
              text: 'Templates & Images',
              items: [
                { text: 'Templates Overview', link: '/guide/templates' },
                { text: 'Create Templates from OCI Image', link: '/guide/tutorials/template-from-image' },
                { text: 'Custom Template Images', link: '/guide/tutorials/bring-your-own-image' },
                { text: 'Commit a Running Sandbox', link: '/guide/tutorials/template-from-sandbox' },
                { text: 'Pre-warm a Template Service', link: '/guide/tutorials/prewarm-template-service' },
                { text: 'Local & Remote Image Practice', link: '/guide/tutorials/template-build-practice' },
                { text: 'Environment Variables', link: '/guide/environment-variables' },
                { text: 'Template Aliases', link: '/guide/template-aliases' },
                { text: 'Dynamic CPU, Memory & Rootfs Resize', link: '/guide/dynamic-cpu-memory-resize' },
                { text: 'MCP in Sandboxes', link: '/guide/mcp-gateway' }
              ]
            },
            {
              text: 'Networking & Security',
              items: [
                { text: 'Network Policy', link: '/guide/network-policy' },
                { text: 'Route-Aware Egress', link: '/guide/route-aware-egress' },
                { text: 'Egress Proxy (Filtering & Secrets)', link: '/guide/security-proxy' },
                { text: 'Sandbox-to-Sandbox Access', link: '/guide/sandbox-to-sandbox' },
                { text: 'Restrict Public Access', link: '/guide/restrict-public-access' },
                { text: 'Authentication', link: '/guide/authentication' },
                { text: 'HTTPS & Domain Resolution', link: '/guide/https-and-domain' },
                { text: 'Network Hardening', link: '/guide/network-hardening' }
              ]
            },
            {
              text: 'Storage',
              items: [
                { text: 'Using Volumes', link: '/guide/volume' },
                { text: 'Volume Plugin Development', link: '/guide/volume-plugin' }
              ]
            },
            {
              text: 'Management Tools',
              items: [
                { text: 'WebUI Dashboard', link: '/guide/webui' },
                { text: 'CLI Tools', link: '/guide/cli-tools' }
              ]
            },
            {
              text: 'Cluster Operations',
              items: [
                { text: 'Node Operations', link: '/guide/node-operations' },
                { text: 'Service Management & Logs', link: '/guide/service-management' },
                {
                  text: 'Scheduling',
                  items: [
                    { text: 'Scheduler Configuration', link: '/guide/cubemaster-scheduler-config' },
                    { text: 'Scheduler Plugins', link: '/guide/scheduler-plugin' }
                  ]
                },
                { text: 'Soft-delete Purge', link: '/guide/soft-delete-purge' },
                { text: 'Component multi-version', link: '/guide/component-multiversion' },
                { text: 'Redis Cluster', link: '/guide/redis-cluster' }
              ]
            },
            {
              text: 'High Availability',
              items: [
                { text: 'Control Plane High Availability', link: '/guide/high-availability/control-plane' },
                { text: 'Data Plane High Availability', link: '/guide/high-availability/data-plane' }
              ]
            },
            {
              text: 'Observability & Performance',
              items: [
                { text: 'Sandbox Observability Deployment', link: '/guide/observability' },
                { text: 'CubeProxy Request Metrics', link: '/guide/cubeproxy-metrics' },
                { text: 'CubeProxy Worker CPU Affinity', link: '/guide/cubeproxy-worker-affinity' },
                { text: 'Sandbox Resource Metrics', link: '/guide/resource-metrics' },
                { text: 'Sandbox Network Metrics', link: '/guide/network-metrics' },
                { text: 'Sandbox Logs', link: '/guide/sandbox-logs' },
                { text: 'Distributed Tracing', link: '/guide/tracing' },
                { text: 'Performance Benchmark', link: '/guide/performance-benchmark' }
              ]
            },
            {
              text: 'Troubleshooting',
              link: '/guide/troubleshooting/',
              items: [
                { text: 'Overview', link: '/guide/troubleshooting/' },
                { text: 'Deployment', link: '/guide/troubleshooting/deployment' },
                { text: 'Templates', link: '/guide/troubleshooting/templates' },
                { text: 'Network CIDR Conflicts', link: '/guide/troubleshooting/local-network-cidr-conflict' },
                { text: 'Host Mount Permissions', link: '/guide/troubleshooting/host-mount-permissions' },
                { text: 'Component Log Locations', link: '/guide/troubleshooting/component-log-locations' }
              ]
            },
            {
              text: 'Features & Integrations',
              items: [
                { text: 'Digital Assistant (Preview)', link: '/guide/digital-assistant' },
                {
                  text: 'Framework & Tool Integrations',
                  link: '/guide/integrations/',
                  collapsed: true,
                  items: [
                    { text: 'Claude Code', link: '/guide/integrations/claude-code' },
                    { text: 'LangChain', link: '/guide/integrations/langchain' },
                    { text: 'Pi Agent', link: '/guide/integrations/pi-agent' },
                    { text: 'LangGraph', link: '/guide/integrations/langgraph' },
                    { text: 'OpenAI Agents SDK', link: '/guide/integrations/openai-agents-sdk' },
                    { text: 'Ubuntu Desktop', link: '/guide/integrations/ubuntu-desktop' }
                  ]
                },
                {
                  text: 'Case Studies',
                  link: '/guide/usecases/',
                  collapsed: true,
                  items: [
                    { text: 'trpc-agent-go', link: '/guide/usecases/trpc-agent-go' },
                    { text: 'Lexmount AI', link: '/guide/usecases/lexmount-browser-agent' },
                    { text: 'Hermes Agent', link: '/guide/usecases/hermes-agent' },
                    { text: 'Lenovo Cloud Agent', link: '/guide/usecases/lenovo-cloud-agent' },
                    { text: 'Horizon Insights', link: '/guide/usecases/horizon-insights' },
                    { text: 'Guangdong Rising', link: '/guide/usecases/guangdong-rising' },
                    { text: 'unisound', link: '/guide/usecases/unisound-rl-rollout' },
                    { text: 'WeKnora', link: '/guide/usecases/weknora' },
                    { text: 'Huajiao', link: '/guide/usecases/huajiao' },
                    { text: 'OpenFuyao', link: '/guide/usecases/openfuyao' },
                    { text: 'Galxe Alva', link: '/guide/usecases/galxe-alva' },
                    { text: 'LambChat', link: '/guide/usecases/lambchat' },
                    { text: 'ouc-online', link: '/guide/usecases/ouc-online' },
                    { text: 'KakuriZai', link: '/guide/usecases/kakurizai' },
                    { text: 'OMA', link: '/guide/usecases/oma' },
                    { text: 'Yuxi', link: '/guide/usecases/yuxi' },
                    { text: 'AnyDev', link: '/guide/usecases/anydev' },
                    { text: 'Huawei', link: '/guide/usecases/huawei-pause-resume' },
                    { text: 'Bayuegua-IP', link: '/guide/usecases/bayuegua-ip' },
                    { text: 'Adataclaw', link: '/guide/usecases/adataclaw' }
                  ]
                }
              ]
            },
            {
              text: 'Maintainer Docs',
              items: [
                { text: 'Blog Maintenance', link: '/guide/maintainer/blog' }
              ]
            }
          ],
          '/architecture/': [
            {
              text: 'System Design',
              items: [
                { text: 'Architecture Overview', link: '/architecture/overview' },
                { text: 'JuiceFS Storage Architecture', link: '/architecture/juicefs-storage' },
                { text: 'Cubestor Storage Architecture', link: '/architecture/cubestor-storage' },
                { text: 'CubeVS Network Model', link: '/architecture/network' }
              ]
            }
          ],
          '/dev/': [
            {
              text: 'Developer Docs',
              items: [
                { text: 'Overview', link: '/dev/' },
                { text: 'Redis Key Convention', link: '/dev/redis-key-spec' },
                { text: 'Sandbox Observability Design', link: '/dev/sandbox-otel-recommendation' }
              ]
            }
          ]
        }
      }
    },
    zh: {
      label: '简体中文',
      lang: 'zh',
      link: '/zh/',
      title: 'CubeSandbox',
      description: '一个极速启动、高并发、安全且轻量化的 AI Agent 沙箱服务',
      themeConfig: {
        nav: [
          { text: '首页', link: '/zh/' },
          { text: '指南', link: '/zh/guide/introduction' },
          { text: '架构', link: '/zh/architecture/overview' },
          {
            text: '社区',
            items: [
              { text: '开发者', link: '/zh/dev/' },
              { text: 'Cube 100 计划', link: '/zh/guide/cube100' },
              { text: '参与贡献', link: 'https://github.com/tencentcloud/CubeSandbox/blob/master/CONTRIBUTING_zh.md' }
            ]
          },
          { text: '博客', link: '/zh/blog/' },
          { text: '更新日志', link: '/zh/changelog/' },
          { text: '质量状态', link: '/zh/guide/quality-status' },
          { text: '贡献者', link: '/zh/contributors' },
          { text: '关于我们', link: '/zh/about-us' }
        ],
        sidebar: {
          '/zh/blog/': [],
          '/zh/guide/': [
            {
              text: '入门',
              items: [
                { text: '产品简介', link: '/zh/guide/introduction' },
                { text: '快速开始', link: '/zh/guide/quickstart' },
                { text: '入门指南', link: '/zh/guide/getting-started' },
                { text: 'E2B 兼容性与差异', link: '/zh/guide/e2b-compatibility' }
              ]
            },
            {
              text: '部署',
              items: [
                { text: 'PVM 部署', link: '/zh/guide/pvm-deploy' },
                { text: '裸金属部署', link: '/zh/guide/bare-metal-deploy' },
                { text: '本地构建部署', link: '/zh/guide/self-build-deploy' },
                { text: '多机集群部署', link: '/zh/guide/multi-node-deploy' },
                { text: '生产部署选型指南', link: '/zh/guide/deployment-selection' },
                {
                  text: 'Kubernetes 部署',
                  link: '/zh/guide/kubernetes/',
                  collapsed: true,
                  items: [
                    { text: '概览', link: '/zh/guide/kubernetes/' },
                    { text: 'Helm 安装', link: '/zh/guide/kubernetes/install' },
                    { text: '架构说明', link: '/zh/guide/kubernetes/architecture' },
                    { text: '升级', link: '/zh/guide/kubernetes/upgrade' },
                    { text: '常见问题', link: '/zh/guide/kubernetes/faq' }
                  ]
                },
                { text: '混合部署', link: '/zh/guide/hybrid-deploy' },
                { text: '离线部署', link: '/zh/guide/offline-deploy' },
                { text: '开发环境（QEMU 虚机）', link: '/zh/guide/dev-environment' },
                { text: '下载与 Release 说明', link: '/zh/guide/downloads' }
              ]
            },
            {
              text: '教程',
              items: [
                { text: '示例项目', link: '/zh/guide/tutorials/examples' },
                {
                  text: 'SDK',
                  collapsed: true,
                  items: [
                    { text: 'Python', link: '/zh/guide/tutorials/sdk/python' },
                    { text: 'Go', link: '/zh/guide/tutorials/sdk/go' },
                    { text: 'Node.js', link: '/zh/guide/tutorials/sdk/nodejs' }
                  ]
                }
              ]
            },
            {
              text: '沙箱',
              items: [
                { text: '沙箱生命周期', link: '/zh/guide/lifecycle' },
                { text: '生命周期 Webhook', link: '/zh/guide/webhooks' },
                { text: '沙箱 QoS', link: '/zh/guide/qos' },
                { text: '沙箱内存节省与回收', link: '/zh/guide/memory-reclaim' },
                { text: '快照、回滚与克隆', link: '/zh/guide/snapshot-rollback-clone' },
                {
                  text: '跨机迁移',
                  collapsed: true,
                  items: [
                    { text: '跨机迁移说明', link: '/zh/guide/cross-node-snapshot/requirements' },
                    { text: 'Cubestor 服务配置', link: '/zh/guide/cross-node-snapshot/cubestor' },
                    { text: 'Cubestor 共享后端插件', link: '/zh/guide/cross-node-snapshot/cubestor-plugins' },
                    { text: 'JuiceFS 服务配置', link: '/zh/guide/cross-node-snapshot/juicefs' }
                  ]
                }
              ]
            },
            {
              text: '模板与镜像',
              items: [
                { text: '模板概览', link: '/zh/guide/templates' },
                { text: '从 OCI 镜像制作模板', link: '/zh/guide/tutorials/template-from-image' },
                { text: '自定义模板镜像', link: '/zh/guide/tutorials/bring-your-own-image' },
                { text: '将运行中的沙箱提交为模板', link: '/zh/guide/tutorials/template-from-sandbox' },
                { text: '预热模板服务', link: '/zh/guide/tutorials/prewarm-template-service' },
                { text: '本地与远程镜像实战', link: '/zh/guide/tutorials/template-build-practice' },
                { text: '环境变量', link: '/zh/guide/environment-variables' },
                { text: '模板别名', link: '/zh/guide/template-aliases' },
                { text: '动态调整 CPU、内存与 Rootfs', link: '/zh/guide/dynamic-cpu-memory-resize' },
                { text: '在沙箱中使用 MCP', link: '/zh/guide/mcp-gateway' }
              ]
            },
            {
              text: '网络与安全',
              items: [
                { text: '网络策略', link: '/zh/guide/network-policy' },
                { text: '路由感知出网', link: '/zh/guide/route-aware-egress' },
                { text: '出网安全代理（过滤与凭证注入）', link: '/zh/guide/security-proxy' },
                { text: '沙箱间互访', link: '/zh/guide/sandbox-to-sandbox' },
                { text: '限制公开访问', link: '/zh/guide/restrict-public-access' },
                { text: 'API 鉴权', link: '/zh/guide/authentication' },
                { text: 'HTTPS 与域名解析', link: '/zh/guide/https-and-domain' },
                { text: '网络加固', link: '/zh/guide/network-hardening' }
              ]
            },
            {
              text: '存储',
              items: [
                { text: 'Volume 使用', link: '/zh/guide/volume' },
                { text: 'Volume 插件开发', link: '/zh/guide/volume-plugin' }
              ]
            },
            {
              text: '管理工具',
              items: [
                { text: 'WebUI 控制台', link: '/zh/guide/webui' },
                { text: '命令行工具', link: '/zh/guide/cli-tools' }
              ]
            },
            {
              text: '集群运维',
              items: [
                { text: '节点相关操作', link: '/zh/guide/node-operations' },
                { text: '服务管理与日志', link: '/zh/guide/service-management' },
                {
                  text: '调度',
                  items: [
                    { text: '调度器配置', link: '/zh/guide/cubemaster-scheduler-config' },
                    { text: '调度插件扩展', link: '/zh/guide/scheduler-plugin' }
                  ]
                },
                { text: '软删除数据清理', link: '/zh/guide/soft-delete-purge' },
                { text: '组件多版本', link: '/zh/guide/component-multiversion' },
                { text: 'Redis Cluster', link: '/zh/guide/redis-cluster' }
              ]
            },
            {
              text: '高可用',
              items: [
                { text: '控制面高可用', link: '/zh/guide/high-availability/control-plane' },
                { text: '数据面高可用', link: '/zh/guide/high-availability/data-plane' }
              ]
            },
            {
              text: '可观测性与性能',
              items: [
                { text: '沙箱可观测性部署', link: '/zh/guide/observability' },
                { text: 'CubeProxy 请求指标', link: '/zh/guide/cubeproxy-metrics' },
                { text: 'CubeProxy 工作进程的 CPU 亲和性', link: '/zh/guide/cubeproxy-worker-affinity' },
                { text: '沙箱资源指标', link: '/zh/guide/resource-metrics' },
                { text: '沙箱网络指标', link: '/zh/guide/network-metrics' },
                { text: '沙箱日志', link: '/zh/guide/sandbox-logs' },
                { text: '分布式链路追踪', link: '/zh/guide/tracing' },
                { text: '性能基准', link: '/zh/guide/performance-benchmark' }
              ]
            },
            {
              text: '故障排查',
              link: '/zh/guide/troubleshooting/',
              items: [
                { text: '排障概览', link: '/zh/guide/troubleshooting/' },
                { text: '部署问题', link: '/zh/guide/troubleshooting/deployment' },
                { text: '模板问题', link: '/zh/guide/troubleshooting/templates' },
                { text: '网络 CIDR 冲突', link: '/zh/guide/troubleshooting/local-network-cidr-conflict' },
                { text: 'Host Mount 权限', link: '/zh/guide/troubleshooting/host-mount-permissions' },
                { text: '组件日志位置', link: '/zh/guide/troubleshooting/component-log-locations' }
              ]
            },
            {
              text: '功能与生态集成',
              items: [
                { text: '数字助手（预览）', link: '/zh/guide/digital-assistant' },
                {
                  text: '框架与工具集成',
                  link: '/zh/guide/integrations/',
                  collapsed: true,
                  items: [
                    { text: 'Claude Code', link: '/zh/guide/integrations/claude-code' },
                    { text: 'LangChain', link: '/zh/guide/integrations/langchain' },
                    { text: 'Pi Agent', link: '/zh/guide/integrations/pi-agent' },
                    { text: 'LangGraph', link: '/zh/guide/integrations/langgraph' },
                    { text: 'OpenAI Agents SDK', link: '/zh/guide/integrations/openai-agents-sdk' },
                    { text: 'Ubuntu 桌面沙箱', link: '/zh/guide/integrations/ubuntu-desktop' }
                  ]
                },
                {
                  text: '案例实践',
                  link: '/zh/guide/usecases/',
                  collapsed: true,
                  items: [
                    { text: 'trpc-agent-go', link: '/zh/guide/usecases/trpc-agent-go' },
                    { text: 'Lexmount AI', link: '/zh/guide/usecases/lexmount-browser-agent' },
                    { text: 'Hermes Agent', link: '/zh/guide/usecases/hermes-agent' },
                    { text: 'Lenovo Cloud Agent', link: '/zh/guide/usecases/lenovo-cloud-agent' },
                    { text: 'Horizon Insights', link: '/zh/guide/usecases/horizon-insights' },
                    { text: 'Guangdong Rising', link: '/zh/guide/usecases/guangdong-rising' },
                    { text: 'unisound', link: '/zh/guide/usecases/unisound-rl-rollout' },
                    { text: 'WeKnora', link: '/zh/guide/usecases/weknora' },
                    { text: 'Huajiao', link: '/zh/guide/usecases/huajiao' },
                    { text: 'OpenFuyao', link: '/zh/guide/usecases/openfuyao' },
                    { text: 'Galxe Alva', link: '/zh/guide/usecases/galxe-alva' },
                    { text: 'LambChat', link: '/zh/guide/usecases/lambchat' },
                    { text: 'ouc-online', link: '/zh/guide/usecases/ouc-online' },
                    { text: 'KakuriZai', link: '/zh/guide/usecases/kakurizai' },
                    { text: 'OMA', link: '/zh/guide/usecases/oma' },
                    { text: 'Yuxi', link: '/zh/guide/usecases/yuxi' },
                    { text: 'AnyDev', link: '/zh/guide/usecases/anydev' },
                    { text: 'Huawei', link: '/zh/guide/usecases/huawei-pause-resume' },
                    { text: 'Bayuegua-IP', link: '/zh/guide/usecases/bayuegua-ip' },
                    { text: 'Adataclaw', link: '/zh/guide/usecases/adataclaw' }
                  ]
                }
              ]
            },
            {
              text: '维护者文档',
              items: [
                { text: '博客维护', link: '/zh/guide/maintainer/blog' }
              ]
            }
          ],
          '/zh/architecture/': [
            {
              text: '系统设计',
              items: [
                { text: '架构概览 (Overview)', link: '/zh/architecture/overview' },
                { text: 'JuiceFS 跨机存储架构', link: '/zh/architecture/juicefs-storage' },
                { text: 'Cubestor 跨机存储架构', link: '/zh/architecture/cubestor-storage' },
                { text: 'CubeVS 网络模型', link: '/zh/architecture/network' }
              ]
            }
          ],
          '/zh/dev/': [
            {
              text: '开发者文档',
              items: [
                { text: '概览', link: '/zh/dev/' },
                { text: 'Redis Key 命名规范', link: '/zh/dev/redis-key-spec' },
                { text: '沙箱可观测性设计', link: '/zh/dev/sandbox-otel-recommendation' }
              ]
            }
          ]
        }
      }
    }
  }
}))
