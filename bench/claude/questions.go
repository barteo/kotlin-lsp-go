package main

// commit is the woocommerce-android commit the answers are of.
const commit = "1524665138c41b59b36378792db0624a84d5a01f"

// question has a known answer, the names of files. The answers were made
// with kcls and checked by reading every text hit and the type of what it
// is called on.
type question struct {
	ask  string
	want []string
}

var questions = []question{
	{"Which file declares the class MultiLiveEvent?",
		[]string{"MultiLiveEvent.kt"}},
	{"Which Kotlin files under src/main call the function getOrderById of the class OrderDetailRepository, other than the one that declares it? Other classes have functions of that name; leave out their calls.",
		[]string{"AddOrderNoteViewModel.kt", "CardReaderPaymentController.kt", "ChangeDueCalculatorViewModel.kt", "CreateShippingLabelViewModel.kt",
			"EditShippingLabelPackagesViewModel.kt", "GetWearableOrderProducts.kt", "OrderCreateEditViewModel.kt", "OrderDetailViewModel.kt",
			"OrderEditingViewModel.kt", "OrderFulfillViewModel.kt", "RefundSummaryViewModel.kt", "WooShippingLabelCreationViewModel.kt"}},
	{"Which Kotlin files under src/main call the function getProduct of the class ProductDetailRepository, other than the one that declares it? Other classes have functions of that name; leave out their calls.",
		[]string{"BlazeCampaignCreationAdDestinationViewModel.kt", "BlazeRepository.kt", "CreateOrderItem.kt", "EditShippingLabelPackagesViewModel.kt",
			"EditVariationAttributesViewModel.kt", "GetChildrenProductInfo.kt", "GetProductRules.kt", "GetShipments.kt",
			"GetUnsupportedParentRestriction.kt", "HasUnsupportedBundledProducts.kt", "MediaFileUploadHandler.kt", "OrderCreationProduct.kt",
			"OrderDetailViewModel.kt", "ProductImagePickerViewModel.kt", "ProductImagesUploadWorker.kt", "ScanToUpdateInventoryViewModel.kt",
			"VariationDetailViewModel.kt", "VariationListViewModel.kt"}},
	{"I'm adding a parameter to the function updateOrderStatus of the class OrderDetailRepository. Which Kotlin files under src/main have a call of it I must change?",
		[]string{"CreateShippingLabelViewModel.kt", "MarkOrderAsComplete.kt", "OrderDetailViewModel.kt", "OrderListViewModel.kt"}},
	{"Which files, tests included, call the function fetchOrderById of the class OrderDetailRepository? WooPosTotalsRepository has one of the same name; leave out its calls.",
		[]string{"CardReaderPaymentController.kt", "CardReaderPaymentControllerTest.kt", "CardReaderPaymentViewModelTest.kt", "OrderDetailViewModel.kt", "OrderDetailViewModelTest.kt"}},
	{"Which files under src/main declare a class that implements the interface AssistantToolHandler, abstract ones included?",
		[]string{"AnalyticsOrdersToolHandler.kt", "CustomersListToolHandler.kt", "OrdersBulkUpdateToolHandler.kt", "OrdersGetToolHandler.kt",
			"OrdersListToolHandler.kt", "OrdersUpdateToolHandler.kt", "ProductVariationsToolHandler.kt", "ProductVariationsUpdateToolHandler.kt",
			"ProductsBulkUpdateToolHandler.kt", "ProductsGetToolHandler.kt", "ProductsListToolHandler.kt", "ProductsUpdateToolHandler.kt",
			"ShowCardsToolHandler.kt", "StubToolHandler.kt"}},
	{"Which files declare a subclass of the class BaseOrderEditingFragment, direct or indirect?",
		[]string{"BaseAddressEditingFragment.kt", "BillingAddressEditingFragment.kt", "CustomerOrderNoteEditingFragment.kt", "ShippingAddressEditingFragment.kt"}},
	{"I'm renaming the function onRefreshRequested of the class OrderDetailViewModel. Which files, tests included, must change, the one that declares it too?",
		[]string{"OrderDetailFragment.kt", "OrderDetailViewModel.kt", "OrderDetailViewModelTest.kt"}},
}
