package appwiregen

import (
	"primeradiant.com/evener/appwire"
	"primeradiant.com/evener/hubapi"
)

// NavigationRESTRoots are the hub navigation shapes clients decode that no
// catalog entry names directly: evener/navigation/read carries them as raw
// JSON, and mutation receipts carry NavigationMutation. Generators register
// them as roots beside the catalog so their types are emitted too.
var NavigationRESTRoots = []any{
	hubapi.NavigationManifest{},
	hubapi.NavigationSectionResource{},
	hubapi.NavigationPinSectionCatalog{},
	hubapi.NavigationProjectCatalog{},
	hubapi.NavigationProjectResource{},
	hubapi.NavigationProjectPage{},
	hubapi.NavigationSessionLocation{},
	hubapi.NavigationSessionSummary{},
	hubapi.NavigationEntityRecord{},
	hubapi.NavigationContainerOwner{},
	hubapi.NavigationOrderContainer{},
	hubapi.NavigationSnapshot{},
	hubapi.NavigationDelta{},
	appwire.NavigationMutation{},
}
