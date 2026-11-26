import { defineStore } from 'pinia'
import { computed, ref } from 'vue'
import { http } from '../api/http'

interface AgentLite { id: string; name: string; region: string }

// 节点名称/地域映射共享 store(总览/详情/监控列表都要用)。
// 带 includeDeleted:已删除节点的历史轮次仍需回显名称而非 ID。
// 使用 Map 做 O(1) 查找,避免总览页上千个节点徽章每次渲染做线性扫描。
export const useAgentsStore = defineStore('agents', () => {
  const agents = ref<AgentLite[]>([])
  const version = ref(0)
  const byId = computed(() => {
    const map = new Map<string, AgentLite>()
    for (const a of agents.value) map.set(a.id, a)
    return map
  })
  async function load() {
    agents.value = (await http.get('/agents?includeDeleted=1')) as unknown as AgentLite[]
    version.value++
  }
  const nameOf = (id: string) => byId.value.get(id)?.name || id.slice(0, 8)
  const regionOf = (id: string) => byId.value.get(id)?.region || ''
  return { agents, version, load, nameOf, regionOf }
})
