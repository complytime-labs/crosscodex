package oscal_test

import (
	"context"
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	oscalTypes "github.com/defenseunicorns/go-oscal/src/types/oscal-1-1-3"

	"github.com/complytime-labs/crosscodex/pkg/oscal"
)

var _ = Describe("Assemble", func() {
	var assembler oscal.Assembler

	BeforeEach(func() {
		assembler = oscal.NewAssembler("")
	})

	Context("valid JSON output", func() {
		It("produces valid OSCAL JSON with correct metadata", func() {
			items := []oscal.ControlItem{
				{
					ID:      "ac-1",
					Title:   "Access Control Policy",
					Text:    "Develop and document access control policy.",
					Class:   oscal.ClassRequirement,
					GroupID: "ac",
				},
			}

			meta := oscal.CatalogMeta{
				Title:   "Test Catalog",
				Version: "1.0.0",
			}

			data, err := assembler.Assemble(context.Background(), &oscal.Tree{Items: items}, meta)
			Expect(err).NotTo(HaveOccurred())

			var wrapper oscalTypes.OscalCompleteSchema
			Expect(json.Unmarshal(data, &wrapper)).To(Succeed())
			Expect(wrapper.Catalog).NotTo(BeNil())
			Expect(wrapper.Catalog.Metadata.Title).To(Equal("Test Catalog"))
			Expect(wrapper.Catalog.Metadata.Version).To(Equal("1.0.0"))
			Expect(wrapper.Catalog.Metadata.OscalVersion).To(Equal("1.1.3"))
			Expect(wrapper.Catalog.UUID).NotTo(BeEmpty())

			Expect(wrapper.Catalog.Groups).NotTo(BeNil())
			groups := *wrapper.Catalog.Groups
			Expect(groups).NotTo(BeEmpty())

			Expect(groups[0].Controls).NotTo(BeNil())
			controls := *groups[0].Controls
			Expect(controls).NotTo(BeEmpty())
			Expect(controls[0].ID).To(Equal("ac-1"))
			Expect(controls[0].Title).To(Equal("Access Control Policy"))
		})
	})

	Context("grouping by GroupID", func() {
		It("groups controls into separate OSCAL groups", func() {
			items := []oscal.ControlItem{
				{ID: "ac-1", Title: "Access Control Policy", Text: "Develop access control policy.", GroupID: "ac"},
				{ID: "ac-2", Title: "Account Management", Text: "Manage accounts.", GroupID: "ac"},
				{ID: "au-1", Title: "Audit Policy", Text: "Develop audit policy.", GroupID: "au"},
			}

			meta := oscal.CatalogMeta{Title: "Multi-Group Catalog", Version: "1.0.0"}

			data, err := assembler.Assemble(context.Background(), &oscal.Tree{Items: items}, meta)
			Expect(err).NotTo(HaveOccurred())

			var wrapper oscalTypes.OscalCompleteSchema
			Expect(json.Unmarshal(data, &wrapper)).To(Succeed())
			Expect(wrapper.Catalog.Groups).NotTo(BeNil())

			groups := *wrapper.Catalog.Groups
			Expect(groups).To(HaveLen(2))

			groupIDs := make(map[string]int)
			for _, group := range groups {
				if group.Controls != nil {
					groupIDs[group.ID] = len(*group.Controls)
				}
			}
			Expect(groupIDs["ac"]).To(Equal(2))
			Expect(groupIDs["au"]).To(Equal(1))
		})
	})

	Context("parent-child wiring", func() {
		It("nests child controls as parts under parent controls", func() {
			items := []oscal.ControlItem{
				{ID: "ac-1", Title: "Access Control Policy", Text: "Parent control", GroupID: "ac"},
				{ID: "ac-1.a", Title: "Policy development", Text: "Child control A", ParentID: "ac-1", GroupID: "ac"},
				{ID: "ac-1.b", Title: "Policy dissemination", Text: "Child control B", ParentID: "ac-1", GroupID: "ac"},
				{ID: "ac-1.b.1", Title: "Dissemination methods", Text: "Grandchild control", ParentID: "ac-1.b", GroupID: "ac"},
			}

			meta := oscal.CatalogMeta{Title: "Parent-Child Catalog", Version: "1.0.0"}

			data, err := assembler.Assemble(context.Background(), &oscal.Tree{Items: items}, meta)
			Expect(err).NotTo(HaveOccurred())

			var wrapper oscalTypes.OscalCompleteSchema
			Expect(json.Unmarshal(data, &wrapper)).To(Succeed())
			Expect(wrapper.Catalog.Groups).NotTo(BeNil())
			groups := *wrapper.Catalog.Groups
			Expect(groups).NotTo(BeEmpty())

			group := groups[0]
			Expect(group.Controls).NotTo(BeNil())
			controls := *group.Controls
			Expect(controls).NotTo(BeEmpty())

			ctrl := controls[0]
			Expect(ctrl.ID).To(Equal("ac-1"))
			Expect(ctrl.Parts).NotTo(BeNil())

			parts := *ctrl.Parts
			var childParts []oscalTypes.Part
			for _, part := range parts {
				if part.Name == "item" {
					childParts = append(childParts, part)
				}
			}
			Expect(childParts).To(HaveLen(2))

			var ac1b *oscalTypes.Part
			for i := range childParts {
				if childParts[i].ID == "ac-1.b" {
					ac1b = &childParts[i]
					break
				}
			}
			Expect(ac1b).NotTo(BeNil(), "expected to find ac-1.b part")
			Expect(ac1b.Parts).NotTo(BeNil())
			Expect(*ac1b.Parts).To(HaveLen(1))

			grandchild := (*ac1b.Parts)[0]
			Expect(grandchild.ID).To(Equal("ac-1.b.1"))
		})
	})

	Context("empty GroupID", func() {
		It("emits an ungrouped item as a top-level control without inventing a group", func() {
			items := []oscal.ControlItem{
				{ID: "misc-1", Title: "Miscellaneous Control", Text: "No group specified", GroupID: ""},
			}

			meta := oscal.CatalogMeta{Title: "Ungrouped Catalog", Version: "1.0.0"}

			data, err := assembler.Assemble(context.Background(), &oscal.Tree{Items: items}, meta)
			Expect(err).NotTo(HaveOccurred())

			var wrapper oscalTypes.OscalCompleteSchema
			Expect(json.Unmarshal(data, &wrapper)).To(Succeed())
			Expect(wrapper.Catalog.Groups).To(BeNil())
			Expect(wrapper.Catalog.Controls).NotTo(BeNil())
			Expect(*wrapper.Catalog.Controls).To(HaveLen(1))
			Expect((*wrapper.Catalog.Controls)[0].ID).To(Equal("misc-1"))
		})
	})

	Context("well-formed JSON", func() {
		It("produces valid JSON that parses as both generic map and OSCAL schema", func() {
			items := []oscal.ControlItem{
				{
					ID:      "test-1",
					Title:   "Test Control",
					Text:    "Test prose with special chars: <>&\"'",
					GroupID: "test",
					Props: map[string]string{
						"key1": "value1",
						"key2": "value2",
					},
				},
			}

			meta := oscal.CatalogMeta{Title: "Test Catalog", Version: "1.0.0"}

			data, err := assembler.Assemble(context.Background(), &oscal.Tree{Items: items}, meta)
			Expect(err).NotTo(HaveOccurred())

			var result map[string]interface{}
			Expect(json.Unmarshal(data, &result)).To(Succeed())
			Expect(result).To(HaveKey("catalog"))

			var wrapper oscalTypes.OscalCompleteSchema
			Expect(json.Unmarshal(data, &wrapper)).To(Succeed())
			Expect(wrapper.Catalog).NotTo(BeNil())
		})
	})
})
