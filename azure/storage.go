package main

import "strings"

const storageAccountType = "Microsoft.Storage/storageAccounts"

// The services of a storage account have their own metrics but are not part of
// the resource lists of Azure. They always exist under the name "default".
// notIn lists the kinds of storage account that do not have the service.
var storageServices = map[string]struct {
	name  string
	notIn []string
}{
	"microsoft.storage/storageaccounts/blobservices":  {"blobServices", []string{"FileStorage"}},
	"microsoft.storage/storageaccounts/fileservices":  {"fileServices", []string{"BlobStorage", "BlockBlobStorage"}},
	"microsoft.storage/storageaccounts/queueservices": {"queueServices", []string{"FileStorage", "BlobStorage", "BlockBlobStorage"}},
	"microsoft.storage/storageaccounts/tableservices": {"tableServices", []string{"FileStorage", "BlobStorage", "BlockBlobStorage"}},
}

func containsFold(list []string, s string) bool {
	for _, v := range list {
		if strings.EqualFold(v, s) {
			return true
		}
	}
	return false
}

// listedTypes returns the types to ask Azure for: storage services are found
// through their storage account.
func listedTypes(types []string) []string {
	listed := make([]string, 0, len(types))
	for _, t := range types {
		if _, ok := storageServices[strings.ToLower(t)]; ok {
			t = storageAccountType
		}
		if !containsFold(listed, t) {
			listed = append(listed, t)
		}
	}
	return listed
}

// expandStorageServices replaces storage accounts by their services as far as
// the configured types ask for it. The name filters of the configuration apply
// to the name of the storage account.
func expandStorageServices(resources []AzureResource, types []string) []AzureResource {
	var services []string
	for _, t := range types {
		if _, ok := storageServices[strings.ToLower(t)]; ok {
			services = append(services, strings.ToLower(t))
		}
	}
	if len(services) == 0 {
		return resources
	}

	expanded := make([]AzureResource, 0, len(resources))
	for _, resource := range resources {
		if !strings.EqualFold(resource.Type, storageAccountType) {
			expanded = append(expanded, resource)
			continue
		}
		if containsFold(types, storageAccountType) {
			expanded = append(expanded, resource)
		}
		for _, t := range services {
			service := storageServices[t]
			if containsFold(service.notIn, resource.Kind) {
				continue
			}
			child := resource
			child.ID = resource.ID + "/" + service.name + "/default"
			child.Type = resource.Type + "/" + service.name
			expanded = append(expanded, child)
		}
	}
	return expanded
}
