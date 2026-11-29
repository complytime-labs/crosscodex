// Package prompt provides versioned prompt template management for LLM operations.
//
// Prompts are YAML files with structured templates, few-shot examples, and
// metadata. The package resolves prompts through a configurable layer stack
// (embedded defaults, user overrides, project overrides, CLI flags) using
// deep merge, then renders templates by substituting ${placeholder} variables
// and assembling the result into a []Message sequence suitable for LLM APIs.
//
// # Usage
//
// Create a registry from configuration:
//
//	reg, err := prompt.NewRegistry(cfg.Prompt)
//	if err != nil {
//	    log.Fatal(err)
//	}
//
// Resolve a prompt (layered, unrendered):
//
//	spec, err := reg.Resolve(ctx, "classify")
//
// Render a prompt with variables:
//
//	resolved, err := reg.Render(ctx, "classify", map[string]string{
//	    "few_shot_examples": "",
//	    "context":           sectionPath,
//	    "title":             controlTitle,
//	    "requirement":       controlText,
//	})
//	// resolved.Messages contains []Message ready for LLM
//	// resolved.ContentHash is SHA-256 of the rendered messages
//
// # Prompt YAML Format
//
//	name: classify
//	version: 1.2.0
//	metadata:
//	  domain: analysis
//	templates:
//	  system: |
//	    Classify the requirement. ${few_shot_examples}
//	  user: |
//	    <requirement>
//	    Context: ${context}
//	    Title: ${title}
//	    ${requirement}
//	    </requirement>
//	few_shot_examples:
//	  - input: "The system shall enforce a 15-minute session timeout."
//	    output: "Technical|Operational"
package prompt
