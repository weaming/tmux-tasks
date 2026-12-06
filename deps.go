package main

import (
	"fmt"
	"strings"
)

// validateDependencies 校验依赖声明：任务必须存在，不能自依赖或成环
func (c *Config) validateDependencies() error {
	for _, task := range c.Tasks {
		for _, depName := range task.DependsOn {
			if depName == task.Name {
				return fmt.Errorf("任务 %s 不能依赖自身", task.Name)
			}
			if _, ok := c.GetTask(depName); !ok {
				return fmt.Errorf("任务 %s 依赖的 %s 不存在", task.Name, depName)
			}
		}
	}

	level := make(map[string]int, len(c.Tasks))
	visiting := make(map[string]int, len(c.Tasks))
	for _, task := range c.Tasks {
		if _, err := c.dependencyLevel(task.Name, level, visiting, nil); err != nil {
			return err
		}
	}
	return nil
}

// dependencyLevel 返回任务的依赖层级，无依赖为 0，依赖越深层级越大
func (c *Config) dependencyLevel(name string, level map[string]int, visiting map[string]int, path []string) (int, error) {
	if l, ok := level[name]; ok {
		return l, nil
	}
	if idx, ok := visiting[name]; ok {
		cycle := append(append([]string(nil), path[idx:]...), name)
		return 0, fmt.Errorf("依赖关系存在环：%s", strings.Join(cycle, " -> "))
	}

	task, ok := c.GetTask(name)
	if !ok {
		return 0, fmt.Errorf("任务 %s 不存在", name)
	}

	visiting[name] = len(path)
	path = append(path, name)
	maxLevel := -1
	for _, depName := range task.DependsOn {
		depLevel, err := c.dependencyLevel(depName, level, visiting, path)
		if err != nil {
			return 0, err
		}
		if depLevel > maxLevel {
			maxLevel = depLevel
		}
	}
	delete(visiting, name)

	level[name] = maxLevel + 1
	return maxLevel + 1, nil
}

// resolveDependencyLevels 把选中任务连同其传递依赖按层级分组：
// 同一层互不依赖可并发启动，层与层之间必须严格先后
func resolveDependencyLevels(cfg *Config, selected []Task) ([][]Task, error) {
	chosen := make(map[string]bool, len(selected))
	pending := append([]Task(nil), selected...)

	for len(pending) > 0 {
		task := pending[0]
		pending = pending[1:]
		if chosen[task.Name] {
			continue
		}
		chosen[task.Name] = true

		for _, depName := range task.DependsOn {
			dep, ok := cfg.GetTask(depName)
			if !ok {
				return nil, fmt.Errorf("任务 %s 依赖的 %s 不存在", task.Name, depName)
			}
			// 禁用任务不因被依赖而拉起
			if dep.Disabled {
				WriteLog("Skip disabled dependency %s required by %s", depName, task.Name)
				continue
			}
			if !chosen[depName] {
				pending = append(pending, dep)
			}
		}
	}

	level := make(map[string]int, len(chosen))
	visiting := make(map[string]int, len(chosen))
	maxLevel := 0
	// 按配置顺序计算层级与分组，保证输出顺序稳定
	for _, task := range cfg.Tasks {
		if !chosen[task.Name] {
			continue
		}
		l, err := cfg.dependencyLevel(task.Name, level, visiting, nil)
		if err != nil {
			return nil, err
		}
		if l > maxLevel {
			maxLevel = l
		}
	}

	levels := make([][]Task, maxLevel+1)
	for _, task := range cfg.Tasks {
		if !chosen[task.Name] {
			continue
		}
		l := level[task.Name]
		levels[l] = append(levels[l], task)
	}

	// 去掉空层，避免依赖被禁用跳过后留下无意义的分段
	compacted := make([][]Task, 0, len(levels))
	for _, tasks := range levels {
		if len(tasks) > 0 {
			compacted = append(compacted, tasks)
		}
	}
	return compacted, nil
}

// dependedTasks 返回被启用任务依赖的任务集合，只有它们的存活会影响下游
func (c *Config) dependedTasks() map[string]bool {
	depended := make(map[string]bool)
	for _, task := range c.Tasks {
		if task.Disabled {
			continue
		}
		for _, depName := range task.DependsOn {
			depended[depName] = true
		}
	}
	return depended
}

// blockedDeps 返回已确认没能启动的依赖名，用于跳过下游任务
func blockedDeps(task Task, blocked map[string]bool) []string {
	var names []string
	for _, depName := range task.DependsOn {
		if blocked[depName] {
			names = append(names, depName)
		}
	}
	return names
}
