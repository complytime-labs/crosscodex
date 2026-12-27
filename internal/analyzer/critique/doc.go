// Package critique implements the critique stage. A critic, by default the
// single gateway alias critic (analysis.critique.models), re-reads every
// verdict the relationship and requires panels accepted and answers UPHOLD or
// REJECT. The default prompt (pkg/prompt/defaults/critique.yaml) shows it the
// two requirements and the kind of link claimed (a relationship or a
// prerequisite) but not the panel's verdict or justifications, and asks for the reason before the verdict, so a model
// reasons before it answers. A verdict is rejected when the share of REJECT
// votes among the valid votes reaches analysis.critique.consensus_threshold:
// vetoed by default (analysis.critique.veto), kept and flagged (outcome
// rejected) when veto is off.
//
// The analyzer only decides. It stores one results.CritiqueResult per
// reviewed verdict, which records every vote's reason. Applying the vetoes
// downstream (mappings, REQUIRES edges, exports) is the pipeline's job.
//
// The proposed verdicts arrive through VerdictProvider, which the pipeline
// implements from the relationship and requires results it has stored. The
// analyzers never import each other.
package critique
